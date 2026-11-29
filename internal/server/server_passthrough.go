package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// registerServerPassthroughs uses the existing model router and process proxy;
// it does not translate native endpoints, bodies or response schemas.
func (s *Server) registerServerPassthroughs(mux *http.ServeMux, auth, concurrency chain.Middleware) {
	for prefix, group := range s.cfg.ServerPassthroughs() {
		middlewares := []chain.Middleware{auth}
		if concurrency != nil {
			middlewares = append(middlewares, concurrency)
		}
		dispatch := chain.New(CreateInflightMiddleware(s.inflight, s.cfg), CreateMetricsMiddleware(s.metrics, s.cfg)).ThenFunc(s.serveLocal)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pathPrefix := "/" + prefix
			escaped := swaputil.EscapedPathSuffix(r.URL.EscapedPath(), pathPrefix)
			r.URL.Path = strings.TrimPrefix(r.URL.Path, pathPrefix)
			r.URL.RawPath = escaped
			if r.URL.Path == "" {
				r.URL.Path = "/"
			}
			requested, streaming, err := serverRequestModel(w, r, s.cfg.MaxRequestBodyBytes())
			if err != nil {
				status := http.StatusBadRequest
				if bodyTooLargeFrom(err) != nil {
					status = http.StatusRequestEntityTooLarge
				}
				swaputil.SendResponse(w, r, status, err.Error())
				return
			}
			id := group.DefaultModel
			if requested != "" {
				var found bool
				id, found = s.cfg.RealModelName(requested)
				if !found {
					swaputil.SendResponse(w, r, http.StatusNotFound, "model is not registered")
					return
				}
				if !group.Models[id] {
					swaputil.SendResponse(w, r, http.StatusBadRequest, "model does not belong to server prefix "+prefix)
					return
				}
			} else if id == "" {
				swaputil.SendResponse(w, r, http.StatusBadRequest, "request has no model and server prefix "+prefix+" has no :default model")
				return
			}
			data := swaputil.ReqContextData{Model: requested, ModelID: id, Streaming: streaming, ApiKey: swaputil.ExtractAPIKey(r), Metadata: make(map[string]string)}
			if data.Model == "" {
				data.Model = id
			}
			// No synthetic loading SSE: native response schemas remain upstream-owned.
			r = r.WithContext(swaputil.SetContext(r.Context(), data))
			dispatch.ServeHTTP(w, r)
		})
		mux.Handle("/"+prefix+"/", chain.New(middlewares...).Then(handler))
		mux.Handle("/"+prefix, chain.New(auth).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
			target := "./" + prefix + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			redirectRelative(w, target, http.StatusPermanentRedirect)
		}))
	}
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
