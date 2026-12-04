package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type serverScopeKey struct{}
type serverClientModelKey struct{}

type serverScope struct {
	prefix string
	group  config.ServerPassthrough
}

func requestServerScope(r *http.Request) (serverScope, bool) {
	scope, ok := r.Context().Value(serverScopeKey{}).(serverScope)
	return scope, ok
}

type nativeServerModelKey struct{}

// Keep the name in the native request separate from the routing result so
// profiles and selectors can run before the wire name is rewritten once.
type nativeServerModel struct {
	requested string
	target    string
	streaming bool
}

func (m nativeServerModel) withRequest(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), nativeServerModelKey{}, m))
}

// registerServerPassthroughs gives the normal API handlers priority and
// forwards remaining native routes through the managed process proxy.
func (s *Server) registerServerPassthroughs(mux, standard *http.ServeMux, auth, concurrency, selectModel chain.Middleware) {
	middlewares := []chain.Middleware{auth}
	if concurrency != nil {
		middlewares = append(middlewares, concurrency)
	}
	dispatch := chain.New(CreateInflightMiddleware(s.inflight, s.cfg), CreateMetricsMiddleware(s.metrics, s.cfg)).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			s.handleProps(w, r)
			return
		}
		s.serveLocal(w, r)
	})
	native := chain.New(middlewares...).Append(s.prepareNativeServerModel, selectModel).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
		scope, _ := requestServerScope(r)
		model := r.Context().Value(nativeServerModelKey{}).(nativeServerModel)
		id := scope.group.DefaultModel
		if model.requested != "" {
			if s.outsideServerScope(scope, model.target) {
				swaputil.SendResponse(w, r, http.StatusBadRequest, "resolved model does not belong to server prefix "+scope.prefix)
				return
			}
			var found bool
			id, found = s.cfg.RealModelName(model.target)
			if !found {
				swaputil.SendResponse(w, r, http.StatusNotFound, "model is not registered")
				return
			}
			if err := rewriteForwardedModel(r, model.requested, id, s.cfg.Models[id].UseModelName); err != nil {
				sendServerModelError(w, r, err)
				return
			}
		} else if id == "" {
			swaputil.SendResponse(w, r, http.StatusBadRequest, "request has no model and server prefix "+scope.prefix+" has no :default model")
			return
		}
		data := swaputil.ReqContextData{Model: model.target, ModelID: id, Streaming: model.streaming, ApiKey: swaputil.ExtractAPIKey(r), Metadata: make(map[string]string)}
		if data.Model == "" {
			data.Model = id
		}
		// No synthetic loading SSE: native response schemas remain upstream-owned.
		r = r.WithContext(swaputil.SetContext(r.Context(), data))
		clientModel := model.requested
		if clientModel == "" {
			clientModel = id
		}
		r = swaputil.WithResponseModelNames(r, clientModel, id, model.target, s.cfg.Models[id].UseModelName)
		dispatch.ServeHTTP(w, r)
	})
	for prefix, group := range s.cfg.ServerPassthroughs() {
		scope := serverScope{prefix: prefix, group: group}
		mux.HandleFunc("/"+prefix+"/", func(w http.ResponseWriter, r *http.Request) {
			pathPrefix := "/" + prefix
			escaped := swaputil.EscapedPathSuffix(r.URL.EscapedPath(), pathPrefix)
			r.URL.Path = strings.TrimPrefix(r.URL.Path, pathPrefix)
			r.URL.RawPath = escaped
			if r.URL.Path == "" {
				r.URL.Path = "/"
			}
			r = r.WithContext(context.WithValue(r.Context(), serverScopeKey{}, scope))
			if handler, pattern := standard.Handler(r); pattern != "" {
				handler.ServeHTTP(w, r)
				return
			}
			native.ServeHTTP(w, r)
		})
		mux.Handle("/"+prefix, chain.New(auth).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
			target := "./" + prefix + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			redirectRelative(w, target, http.StatusPermanentRedirect)
		}))
	}
}

func (s *Server) prepareNativeServerModel(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope, _ := requestServerScope(r)
		requested, streaming, err := serverRequestModel(w, r, s.cfg.MaxRequestBodyBytes())
		if err != nil {
			sendServerModelError(w, r, err)
			return
		}
		publicModel := requested
		if publicModel == "" {
			publicModel = scope.group.DefaultModel
		}
		if publicModel != "" && !s.tailcatAllowsModel(r, publicModel) {
			http.NotFound(w, r)
			return
		}
		if s.outsideServerScope(scope, requested) {
			swaputil.SendResponse(w, r, http.StatusBadRequest, "model does not belong to server prefix "+scope.prefix)
			return
		}
		target := requested
		if replacement, pinned := s.cfg.Profiles[s.ActiveProfile()].Pins[requested]; pinned {
			if replacement == "" {
				swaputil.SendResponse(w, r, http.StatusNotFound, "model is disabled by the active profile")
				return
			}
			target = replacement
		}
		model := nativeServerModel{requested: requested, target: target, streaming: streaming}
		next.ServeHTTP(w, model.withRequest(r))
	})
}

// Tailcat authorizes the public name before aliases, profile pins or selectors
// resolve it, matching the unprefixed inference policy.
func (s *Server) tailcatAllowsModel(r *http.Request, publicModel string) bool {
	if !isTailcatRequest(r.Context()) {
		return true
	}
	return s.cfg.Tailcat != nil && tailcatModelAllowed(s.cfg.Tailcat.Models, publicModel)
}

func (s *Server) outsideServerScope(scope serverScope, model string) bool {
	if model == "" {
		return false
	}
	if id, local := s.cfg.RealModelName(model); local {
		return !scope.group.Models[id]
	}
	_, _, peer := s.cfg.ResolvePeerModel(model)
	return peer
}

// rewriteForwardedModel changes existing identifiers still using the client
// name, preserving both the routing context and any explicit filter rewrite.
func rewriteForwardedModel(r *http.Request, oldName, modelID, newName string) error {
	if newName == "" {
		newName = modelID
	}
	if oldName == newName {
		return nil
	}
	r.URL.RawQuery = rewriteModelParam(r.URL.RawQuery, oldName, newName)
	if r.URL.Path == "/v1/models/"+oldName {
		r.URL.Path = "/v1/models/" + newName
		r.URL.RawPath = "/v1/models/" + url.PathEscape(newName)
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	contentType := r.Header.Get("Content-Type")
	mediaType, params, _ := mime.ParseMediaType(contentType)
	isJSON := mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
	if !isJSON && contentType != "" && mediaType != "application/x-www-form-urlencoded" && mediaType != "multipart/form-data" {
		return nil
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return err
	}
	var updated []byte
	switch {
	case isJSON || contentType == "":
		model := gjson.GetBytes(body, "model")
		if model.Type == gjson.String && model.Str == oldName {
			updated, err = sjson.SetBytes(body, "model", newName)
		}
	case mediaType == "application/x-www-form-urlencoded":
		form := rewriteModelParam(string(body), oldName, newName)
		if form != string(body) {
			updated = []byte(form)
		}
	case mediaType == "multipart/form-data":
		updated, err = rewriteNativeMultipart(body, params["boundary"], oldName, newName)
	}
	if err != nil {
		return err
	}
	if updated != nil {
		body = updated
		r.ContentLength = int64(len(body))
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		r.TransferEncoding = nil
		r.Header.Del("Transfer-Encoding")
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

// Preserve unrelated query/form fields and their original escaping and order.
func rewriteModelParam(raw, oldName, newName string) string {
	fields := strings.Split(raw, "&")
	for i, field := range fields {
		key, value, _ := strings.Cut(field, "=")
		decodedKey, _ := url.QueryUnescape(key)
		decodedValue, _ := url.QueryUnescape(value)
		if decodedKey == "model" && decodedValue == oldName {
			fields[i] = key + "=" + url.QueryEscape(newName)
		}
	}
	return strings.Join(fields, "&")
}

func rewriteNativeMultipart(body []byte, boundary, oldName, newName string) ([]byte, error) {
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var out bytes.Buffer
	writer := multipart.NewWriter(&out)
	if err := writer.SetBoundary(boundary); err != nil {
		return nil, err
	}
	changed := false
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		var content io.Reader = part
		if part.FormName() == "model" && part.FileName() == "" {
			value, err := io.ReadAll(part)
			if err != nil {
				return nil, err
			}
			content = bytes.NewReader(value)
			decoded := value
			if strings.EqualFold(part.Header.Get("Content-Transfer-Encoding"), "quoted-printable") {
				decoded, err = io.ReadAll(quotedprintable.NewReader(content))
				if err != nil {
					return nil, err
				}
				content = bytes.NewReader(value)
			}
			if string(decoded) == oldName {
				part.Header.Del("Content-Transfer-Encoding")
				content = strings.NewReader(newName)
				changed = true
			}
		}
		field, err := writer.CreatePart(part.Header)
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(field, content); err != nil {
			return nil, err
		}
	}
	if !changed {
		return nil, nil
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Validate the original identifier before profile or selector rewrites can
// obscure an explicitly requested model from another namespace.
func (s *Server) checkRequestedServerModel(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scope, ok := requestServerScope(r); ok {
			requested, _, err := serverRequestModel(w, r, s.cfg.MaxRequestBodyBytes())
			if err != nil {
				sendServerModelError(w, r, err)
				return
			}
			if !s.tailcatAllowsModel(r, requested) {
				http.NotFound(w, r)
				return
			}
			if s.outsideServerScope(scope, requested) {
				swaputil.SendResponse(w, r, http.StatusBadRequest, "model does not belong to server prefix "+scope.prefix)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), serverClientModelKey{}, requested))
		}
		next.ServeHTTP(w, r)
	})
}

// Check again after the normal pipeline has resolved profiles and selectors.
func (s *Server) checkResolvedServerModel(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scope, ok := requestServerScope(r); ok {
			data, _ := swaputil.ReadContext(r.Context())
			if !scope.group.Models[data.ModelID] {
				if _, local := s.cfg.Models[data.ModelID]; local || s.peer.Handles(data.ModelID) {
					swaputil.SendResponse(w, r, http.StatusBadRequest, "resolved model does not belong to server prefix "+scope.prefix)
				} else {
					swaputil.SendResponse(w, r, http.StatusNotFound, "model is not registered")
				}
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func sendServerModelError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusBadRequest
	if bodyTooLargeFrom(err) != nil {
		status = http.StatusRequestEntityTooLarge
	}
	swaputil.SendResponse(w, r, status, err.Error())
}

// serverRequestModel inspects only standard routing fields. Buffered bodies are
// restored byte-for-byte; unknown media types stay streaming and use query/path
// routing or the explicit default. Conflicting identifiers never fall back.
func serverRequestModel(w http.ResponseWriter, r *http.Request, maxBytes int64) (model string, streaming bool, err error) {
	identify := func(candidate string) error {
		if candidate == "" {
			return nil
		}
		if model != "" && model != candidate {
			return fmt.Errorf("conflicting model identifiers")
		}
		model = candidate
		return nil
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", false, fmt.Errorf("invalid query string")
	}
	for _, candidate := range query["model"] {
		if err := identify(candidate); err != nil {
			return "", false, err
		}
	}
	streaming = query.Get("stream") == "true"
	if strings.HasPrefix(r.URL.Path, "/v1/models/") {
		if err := identify(strings.TrimPrefix(r.URL.Path, "/v1/models/")); err != nil {
			return "", false, err
		}
	}
	if r.ContentLength > maxBytes {
		return "", false, &http.MaxBytesError{Limit: maxBytes}
	}
	if r.Body == nil || r.Body == http.NoBody {
		return model, streaming, nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	contentType := r.Header.Get("Content-Type")
	mediaType, params, parseErr := mime.ParseMediaType(contentType)
	unlabelled := contentType == ""
	isJSON := mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
	if !unlabelled && parseErr != nil {
		return "", false, fmt.Errorf("invalid Content-Type")
	}
	if !unlabelled && !isJSON && mediaType != "application/x-www-form-urlencoded" && mediaType != "multipart/form-data" {
		return model, streaming, nil
	}
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return "", false, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if len(bytes.TrimSpace(body)) == 0 {
		return model, streaming, nil
	}
	if unlabelled {
		first := bytes.TrimSpace(body)[0]
		isJSON = first == '{' || first == '['
	}
	switch {
	case isJSON:
		if !json.Valid(body) {
			return "", false, fmt.Errorf("invalid JSON request")
		}
		if bytes.TrimSpace(body)[0] != '{' {
			return model, streaming, nil
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.Token()
		seenModel := false
		for decoder.More() {
			key, _ := decoder.Token()
			var value json.RawMessage
			if err := decoder.Decode(&value); err != nil {
				return "", false, err
			}
			switch key {
			case "model":
				if seenModel {
					return "", false, fmt.Errorf("duplicate model field")
				}
				seenModel = true
				var candidate string
				if err := json.Unmarshal(value, &candidate); err != nil {
					return "", false, fmt.Errorf("model must be a string")
				}
				if err := identify(candidate); err != nil {
					return "", false, err
				}
			case "stream":
				var requested bool
				if json.Unmarshal(value, &requested) == nil {
					streaming = requested
				}
			}
		}
	case mediaType == "application/x-www-form-urlencoded":
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return "", false, fmt.Errorf("invalid form body")
		}
		for _, candidate := range form["model"] {
			if err := identify(candidate); err != nil {
				return "", false, err
			}
		}
		if form.Get("stream") != "" {
			streaming = form.Get("stream") == "true"
		}
	case mediaType == "multipart/form-data":
		reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", false, fmt.Errorf("invalid multipart body")
			}
			if part.FileName() != "" {
				continue
			}
			switch part.FormName() {
			case "model":
				value, err := io.ReadAll(part)
				if err != nil {
					return "", false, err
				}
				if err := identify(string(value)); err != nil {
					return "", false, err
				}
			case "stream":
				value, err := io.ReadAll(part)
				if err != nil {
					return "", false, err
				}
				streaming = string(value) == "true"
			}
		}
	}
	return model, streaming, nil
}
