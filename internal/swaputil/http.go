package swaputil

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type contextkey struct {
	name string
}

type ReqContextData struct {
	ApiKey           string
	Model            string
	ModelID          string
	Streaming        bool
	SendLoadingState bool
	// NoEvict makes the scheduler reject the request with ErrWouldEvict
	// instead of stopping another model or queueing behind other work. Set
	// only by internal callers (hooks.on_unload.restore), never from a client.
	NoEvict bool
	// Metadata is a request-scoped key/value bag that handlers may mutate
	// while processing. The metrics middleware copies it into ActivityLogEntry.
	Metadata map[string]string
}

const MaxMultiPartSize = 32 << 20

var (
	ReqContextKey        = &contextkey{"context"}
	ErrNoModelInContext  = fmt.Errorf("no model in request context")
	ErrNoRouterFound     = fmt.Errorf("no router found for model")
	ErrNoPeerModelFound  = fmt.Errorf("peer model not found")
	ErrNoLocalModelFound = fmt.Errorf("local model not found")
	ErrWouldEvict        = fmt.Errorf("loading the model would evict another model")
	ErrInferencePaused   = fmt.Errorf("all inference is paused")
	ErrModelPaused       = fmt.Errorf("model inference is paused")
	ErrLocksUnreadable   = fmt.Errorf("inference locks could not be read")
)

// IsWebSocketUpgrade reports whether r contains a valid websocket protocol
// upgrade request. Header token comparisons are case-insensitive and support
// comma-separated or repeated header values.
func IsWebSocketUpgrade(r *http.Request) bool {
	return headerContainsToken(r.Header.Values("Connection"), "upgrade") &&
		headerContainsToken(r.Header.Values("Upgrade"), "websocket")
}

func headerContainsToken(values []string, token string) bool {
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// ShouldIgnoreWebsocket reports whether r is a websocket request whose local
// model configuration opts out of websocket lifecycle activity.
func ShouldIgnoreWebsocket(r *http.Request, cfg config.Config) bool {
	if !IsWebSocketUpgrade(r) {
		return false
	}
	data, err := FetchContext(r, cfg)
	if err != nil {
		return false
	}
	mc, ok := cfg.Models[data.ModelID]
	return ok && mc.Compat.IgnoreWebsockets
}

// StatusClientClosedRequest mirrors nginx's non-standard 499 "Client Closed
// Request". llama-swap records it when a client disconnects before any
// response was written, so an abandoned request is not filed as a success (a
// cancelled cold-start load) or blamed on the upstream (a 502 from the reverse
// proxy). It is never written to the connection — the client is already gone —
// so it only ever appears in the access log and the activity store.
const StatusClientClosedRequest = 499

// StatusMarker is implemented by the response recorders in the middleware
// chain. It lets a status be recorded for logging and metrics without writing
// anything to the client.
type StatusMarker interface {
	// MarkStatus records code as the response status without writing it to
	// the connection. Recorders that wrap another writer forward the call so
	// every recorder in the chain agrees on the status.
	MarkStatus(code int)
	// WroteHeader reports whether a response status has already been written.
	WroteHeader() bool
}

// clientCtxKey carries the connection's own context past middleware that derive
// cancellable child contexts from it.
type clientCtxKey struct{}

// SetClientContext returns ctx carrying clientCtx as the client connection's
// context, so a later cancellation can be attributed correctly.
func SetClientContext(ctx, clientCtx context.Context) context.Context {
	return context.WithValue(ctx, clientCtxKey{}, clientCtx)
}

// WithClientContext returns r with its current context remembered as the client
// connection's own. Call it before any middleware derives a cancellable child
// context, so a request aborted server-side is not mistaken for a client that
// hung up.
func WithClientContext(r *http.Request) *http.Request {
	return r.WithContext(SetClientContext(r.Context(), r.Context()))
}

// ClientContext returns the client connection's context as remembered by
// WithClientContext, falling back to ctx itself when none was recorded.
func ClientContext(ctx context.Context) context.Context {
	if clientCtx, ok := ctx.Value(clientCtxKey{}).(context.Context); ok {
		return clientCtx
	}
	return ctx
}

// ResponseStarted reports whether a response status has already reached the
// client, in which case an error handler has nothing useful left to send.
func ResponseStarted(w http.ResponseWriter) bool {
	marker, ok := w.(StatusMarker)
	return ok && marker.WroteHeader()
}

// MarkClientClosed records StatusClientClosedRequest on w when the client
// connection itself went away before any response status was written. It
// reports whether the sentinel was recorded.
//
// The test is deliberately the client's own context rather than the request's:
// middleware derive cancellable children from it (the inflight tracker, which
// an operator can cancel from the UI, and the peer router's shutdown link), and
// a request killed server-side still has a live client that must be answered
// normally. Blaming that client would be the same misattribution this sentinel
// exists to fix.
//
// When it does apply, nothing is sent: the connection is already gone, and on a
// streamed response the upstream may have flushed headers long ago, where a
// late WriteHeader would only produce "superfluous response.WriteHeader" spam.
// A response that already started keeps the status it really had.
func MarkClientClosed(w http.ResponseWriter, r *http.Request) bool {
	marker, ok := w.(StatusMarker)
	if !ok || marker.WroteHeader() || ClientContext(r.Context()).Err() == nil {
		return false
	}
	marker.MarkStatus(StatusClientClosedRequest)
	return true
}

func SendError(w http.ResponseWriter, r *http.Request, err error) {
	// Guarded here as well as in SendResponse because the HTTPError branch
	// below writes its own body rather than delegating. See SendResponse.
	if ResponseStarted(w) {
		return
	}

	var httpErr HTTPError
	if errors.As(err, &httpErr) {
		for k, v := range httpErr.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(httpErr.StatusCode())
		_, _ = w.Write(httpErr.Body()) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter
		return
	}

	switch {
	case errors.Is(err, ErrNoModelInContext):
		SendResponse(w, r, http.StatusNotFound, "no model id could be identified")
	case errors.Is(err, ErrNoPeerModelFound):
		SendResponse(w, r, http.StatusNotFound, "no peer found for requested model")
	case errors.Is(err, ErrNoLocalModelFound):
		SendResponse(w, r, http.StatusNotFound, "no local server found for requested model")
	case errors.Is(err, ErrNoRouterFound):
		SendResponse(w, r, http.StatusNotFound, "no router for requested model")
	case errors.Is(err, ErrWouldEvict):
		SendResponse(w, r, http.StatusConflict, ErrWouldEvict.Error())
	case errors.Is(err, ErrInferencePaused):
		SendResponse(w, r, http.StatusServiceUnavailable, ErrInferencePaused.Error())
	case errors.Is(err, ErrModelPaused):
		SendResponse(w, r, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, ErrLocksUnreadable):
		// The cause is a store error, which is not for the client.
		SendResponse(w, r, http.StatusServiceUnavailable, ErrLocksUnreadable.Error())
	default:
		SendResponse(w, r, http.StatusInternalServerError, fmt.Sprintf("unspecific error: %v", err))
	}
}

// SendResponse detects what content type the client prefers and returns an
// error response in that format. JSON responses use the OpenAI-compatible
// envelope, where "error" is an object rather than a string.
func SendResponse(w http.ResponseWriter, r *http.Request, status int, message string) {
	// A response that already started cannot carry a status any more, and this
	// body would be appended to whatever the client is mid-way through reading
	// — corrupting a stream rather than reporting the error. Callers that can
	// still report in-band (the loading stream frames it as SSE) do so before
	// reaching here; for the rest, dropping it is the lesser harm.
	if ResponseStarted(w) {
		return
	}

	acceptHeader := r.Header.Get("Accept")
	if strings.Contains(acceptHeader, "text/plain") {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(fmt.Sprintf("llama-swap: %s", message))) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter,go.lang.security.audit.xss.no-printf-in-responsewriter.no-printf-in-responsewriter
		return
	}

	if strings.Contains(acceptHeader, "text/html") {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(fmt.Sprintf(`<html><body><h1>llama-swap</h1><p>%s</p></body></html>`, html.EscapeString(message)))) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter,go.lang.security.audit.xss.no-printf-in-responsewriter.no-printf-in-responsewriter
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(NewErrorEnvelope(status, message, "").JSON()) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter
}

// FetchContext will attempt to get the model id from the context, then
// from an /upstream/<model> path prefix, then from the request body/query.
// If it extracts the model it will store it in the context for downstream
// handlers. An error will be returned when a model cannot be identified.
func FetchContext(r *http.Request, cfg config.Config) (ReqContextData, error) {
	data, ok := ReadContext(r.Context())
	if ok {
		return data, nil
	}

	if strings.HasPrefix(r.URL.Path, "/upstream/") {
		if data, ok := extractUpstreamContext(r, cfg); ok {
			*r = *r.WithContext(SetContext(r.Context(), data))
			return data, nil
		}
		return ReqContextData{}, ErrNoModelInContext
	}

	data, err := extractContext(r)
	if err != nil {
		// Keep the read error so callers can tell a body over its size cap
		// (*http.MaxBytesError) from a request that names no model.
		return ReqContextData{}, fmt.Errorf("%w: %w", ErrNoModelInContext, err)
	}
	if data.Model != "" {
		realName, _ := cfg.RealModelName(data.Model)
		if realName == "" {
			realName = data.Model
		}
		data.ModelID = realName
		if mc, ok := cfg.Models[realName]; ok {
			data.SendLoadingState = mc.SendLoadingState != nil && *mc.SendLoadingState
		}
		*r = *r.WithContext(SetContext(r.Context(), data))
		return data, nil
	}

	return ReqContextData{}, ErrNoModelInContext
}

// modelInQuery reports whether a request encodes its model id in the URL query
// instead of a body. These are the model-dispatched GET endpoints (/props,
// /v1/audio/voices, /v1/videos/...) and DELETE endpoints
// (/v1/videos/{video_id}), where the resource id alone doesn't identify which
// backend owns it.
func modelInQuery(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodDelete
}

// ExtractModel returns the model name encoded in a request without caching
// request data in its context.
func ExtractModel(r *http.Request) (string, error) {
	data, err := extractContext(r)
	return data.Model, err
}

// ReplaceRequestModel replaces model with replacement wherever the request
// encodes its model ID. It returns a request whose cached model context has
// been invalidated so downstream handlers resolve the replacement normally.
func ReplaceRequestModel(r *http.Request, model, replacement string) (*http.Request, error) {
	if strings.HasPrefix(r.URL.Path, "/upstream/") {
		upstreamPath := strings.TrimPrefix(r.PathValue("upstreamPath"), "/")
		if upstreamPath != model && !strings.HasPrefix(upstreamPath, model+"/") {
			return r, nil
		}

		// Preserve the client's escaping of the path after the model name before
		// URL.Path is rewritten below.
		escapedRemaining := EscapedPathSuffix(r.URL.EscapedPath(), "/upstream/"+model)

		remainingPath := strings.TrimPrefix(upstreamPath, model)
		rewrittenPath := replacement + remainingPath
		if replacement == "" {
			rewrittenPath = ""
		}
		r.SetPathValue("upstreamPath", rewrittenPath)
		r.URL.Path = "/upstream/" + rewrittenPath
		r.URL.RawPath = ""
		if replacement != "" && escapedRemaining != "" {
			prefix := (&url.URL{Path: "/upstream/" + replacement}).EscapedPath()
			r.URL.RawPath = prefix + escapedRemaining
		}
		return invalidateRequestContext(r), nil
	}

	current, err := ExtractModel(r)
	if err != nil {
		return r, err
	}
	if current != model {
		return r, nil
	}

	if modelInQuery(r) {
		query := r.URL.Query()
		query.Set("model", replacement)
		r.URL.RawQuery = query.Encode()
		return invalidateRequestContext(r), nil
	}

	// Body-carrying methods may also pass the model in the query: extractContext
	// resolves them through r.Form, which merges the URL query into the parsed
	// body. Keep both in sync so nothing downstream sees the original id.
	if query := r.URL.Query(); query.Get("model") == model {
		query.Set("model", replacement)
		r.URL.RawQuery = query.Encode()
	}

	contentType := r.Header.Get("Content-Type")
	switch {
	case strings.Contains(contentType, "application/json"):
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return r, fmt.Errorf("could not read request body")
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		body, err = sjson.SetBytes(body, "model", replacement)
		if err != nil {
			return r, fmt.Errorf("could not rewrite model in JSON body: %w", err)
		}
		replaceRequestBody(r, body)
	case strings.Contains(contentType, "multipart/form-data"):
		// #nosec G120 -- in-memory parsing is bounded to MaxMultiPartSize (32MB);
		// a hard total-size cap would break the large audio/image uploads this
		// proxy must forward.
		if err := r.ParseMultipartForm(MaxMultiPartSize); err != nil {
			return r, fmt.Errorf("could not parse multipart form: %w", err)
		}
		form := r.MultipartForm
		defer form.RemoveAll()
		body, rewrittenContentType, err := replaceMultipartModel(form, replacement)
		if err != nil {
			return r, err
		}
		r.MultipartForm = nil
		r.Form = nil
		r.PostForm = nil
		r.Header.Set("Content-Type", rewrittenContentType)
		replaceRequestBody(r, body)
	case strings.Contains(contentType, "application/x-www-form-urlencoded"):
		if err := r.ParseForm(); err != nil {
			return r, fmt.Errorf("could not parse form: %w", err)
		}
		r.PostForm.Set("model", replacement)
		replaceRequestBody(r, []byte(r.PostForm.Encode()))
		// ParseForm leaves r.Form holding the old model and does nothing on a
		// second call, so clear the parsed fields as the multipart case does:
		// later handlers then read the model from the rewritten body.
		r.Form = nil
		r.PostForm = nil
	default:
		if err := r.ParseForm(); err != nil {
			return r, fmt.Errorf("could not parse form: %w", err)
		}
		r.PostForm.Set("model", replacement)
		replaceRequestBody(r, []byte(r.PostForm.Encode()))
	}

	return invalidateRequestContext(r), nil
}

func invalidateRequestContext(r *http.Request) *http.Request {
	if _, ok := ReadContext(r.Context()); !ok {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), ReqContextKey, struct{}{}))
}

func replaceRequestBody(r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.Header.Del("Transfer-Encoding")
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r.ContentLength = int64(len(body))
}

func replaceMultipartModel(form *multipart.Form, replacement string) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	for key, values := range form.Value {
		for _, value := range values {
			if key == "model" {
				value = replacement
			}
			field, err := mw.CreateFormField(key)
			if err != nil {
				return nil, "", fmt.Errorf("error recreating form field %s: %w", key, err)
			}
			if _, err := field.Write([]byte(value)); err != nil {
				return nil, "", fmt.Errorf("error writing form field %s: %w", key, err)
			}
		}
	}

	for key, headers := range form.File {
		for _, fh := range headers {
			// Reuse the part's original headers: CreateFormFile would replace
			// the client's Content-Type (e.g. image/png) with
			// application/octet-stream, which some upstreams reject.
			part, err := mw.CreatePart(fh.Header)
			if err != nil {
				return nil, "", fmt.Errorf("error recreating form file %s: %w", key, err)
			}
			file, err := fh.Open()
			if err != nil {
				return nil, "", fmt.Errorf("error opening uploaded file %s: %w", key, err)
			}
			if _, err := io.Copy(part, file); err != nil {
				_ = file.Close()
				return nil, "", fmt.Errorf("error copying file data %s: %w", key, err)
			}
			_ = file.Close()
		}
	}

	if err := mw.Close(); err != nil {
		return nil, "", fmt.Errorf("error finalizing multipart form: %w", err)
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// extractUpstreamContext resolves the model from an /upstream/<model>/... path.
func extractUpstreamContext(r *http.Request, cfg config.Config) (ReqContextData, bool) {
	searchName, realName, _, found := FindModelInPath(cfg, strings.TrimPrefix(r.URL.Path, "/upstream"))
	if !found {
		return ReqContextData{}, false
	}
	return ReqContextData{
		Model:            searchName,
		ModelID:          realName,
		ApiKey:           ExtractAPIKey(r),
		Streaming:        r.URL.Query().Get("stream") == "true",
		SendLoadingState: sendLoadingState(cfg, realName),
		Metadata:         make(map[string]string),
	}, true
}

// sendLoadingState reports whether the configured model wants loading-state SSEs.
func sendLoadingState(cfg config.Config, modelID string) bool {
	if mc, ok := cfg.Models[modelID]; ok {
		return mc.SendLoadingState != nil && *mc.SendLoadingState
	}
	return false
}

// FindModelInPath walks a slash-separated path, building up segments until one
// matches a configured model. This resolves model names that contain slashes
// (e.g. "author/model"). Returns the matched name, its real model ID, the
// remaining path, and whether a match was found.
func FindModelInPath(cfg config.Config, path string) (searchName, realName, remainingPath string, found bool) {
	parts := strings.Split(strings.TrimSpace(path), "/")
	name := ""

	for i, part := range parts {
		if part == "" {
			continue
		}
		if name == "" {
			name = part
		} else {
			name = name + "/" + part
		}

		if modelID, ok := cfg.ResolveBaseModel(name); ok {
			searchName = name
			realName = modelID
			remainingPath = "/" + strings.Join(parts[i+1:], "/")
			found = true
		}
	}

	return
}

// EscapedPathSuffix removes decodedPrefix from escapedPath while leaving the
// remaining percent-encoding untouched. Decoded paths cannot identify the
// boundary alone: a model name such as "author/model" may have arrived as the
// single escaped segment "author%2Fmodel".
func EscapedPathSuffix(escapedPath, decodedPrefix string) string {
	rawIndex, prefixIndex := 0, 0
	for rawIndex < len(escapedPath) && prefixIndex < len(decodedPrefix) {
		end := rawIndex + 1
		if escapedPath[rawIndex] == '%' {
			end = rawIndex + 3
		} else {
			_, size := utf8.DecodeRuneInString(escapedPath[rawIndex:])
			end = rawIndex + size
		}
		if end > len(escapedPath) {
			return ""
		}

		decoded, err := url.PathUnescape(escapedPath[rawIndex:end])
		if err != nil || !strings.HasPrefix(decodedPrefix[prefixIndex:], decoded) {
			return ""
		}
		rawIndex = end
		prefixIndex += len(decoded)
	}
	if prefixIndex != len(decodedPrefix) {
		return ""
	}
	return escapedPath[rawIndex:]
}

func SetContext(ctx context.Context, data ReqContextData) context.Context {
	return context.WithValue(ctx, ReqContextKey, data)
}

func ReadContext(ctx context.Context) (ReqContextData, bool) {
	data, ok := ctx.Value(ReqContextKey).(ReqContextData)
	return data, ok
}

// SetReqData attaches a key/value pair to the request context's metadata map.
// The metadata map must already exist in the context's ReqContextData; callers
// should ensure FetchContext has run or initialize the map themselves.
// It returns an error for nil contexts or contexts without request data.
func SetReqData(ctx context.Context, key, value string) error {
	if ctx == nil {
		return fmt.Errorf("cannot set request metadata on nil context")
	}
	data, ok := ReadContext(ctx)
	if !ok {
		return fmt.Errorf("no request context data found")
	}
	if data.Metadata == nil {
		return fmt.Errorf("no metadata map in request context")
	}
	data.Metadata[key] = value
	return nil
}

// extractContext pulls fields from an HTTP request into a ReqContextData,
// returning whatever is available. For GET and DELETE requests it reads query
// parameters. For POST requests it inspects Content-Type and parses JSON,
// multipart/form-data, or application/x-www-form-urlencoded bodies. The
// request body is always restored before returning. An error is returned only
// for I/O or parse failures, not for missing fields.
func extractContext(r *http.Request) (ReqContextData, error) {

	apiKey := ExtractAPIKey(r)

	if modelInQuery(r) {
		q := r.URL.Query()
		return ReqContextData{
			Model:     q.Get("model"),
			Streaming: q.Get("stream") == "true",
			ApiKey:    apiKey,
			Metadata:  make(map[string]string),
		}, nil
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		return ReqContextData{}, fmt.Errorf("error reading request body: %w", err)
	}
	defer func() {
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}()

	contentType := r.Header.Get("Content-Type")

	if strings.Contains(contentType, "application/json") {
		return ReqContextData{
			Model:     gjson.GetBytes(bodyBytes, "model").String(),
			Streaming: gjson.GetBytes(bodyBytes, "stream").Bool(),
			ApiKey:    apiKey,
			Metadata:  make(map[string]string),
		}, nil
	}

	// Form parsers read from r.Body, so feed them a fresh reader over the
	// buffered bytes. The deferred restore above will reset r.Body again
	// after parsing.
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	if strings.Contains(contentType, "multipart/form-data") {
		// Uploads larger than MaxMultiPartSize are spooled to temp files.
		// ParseMultipartForm can set MultipartForm and still fail (a URL
		// query parse error falls through after the read), so clean up on
		// every path: the server only removes the form of the request it
		// created, and middlewares pass WithContext copies. The body is
		// restored from bodyBytes, so later handlers can parse it again;
		// clear the parsed fields so a re-parse starts fresh instead of
		// appending duplicate values to the old ones.
		defer func() {
			if r.MultipartForm != nil {
				r.MultipartForm.RemoveAll() // #nosec G104 -- best-effort temp-file cleanup in a defer; nothing actionable on failure
				r.MultipartForm = nil
				r.Form = nil
				r.PostForm = nil
			}
		}()
		// #nosec G120 -- parses from the already-buffered body; in-memory use is
		// bounded to MaxMultiPartSize (32MB). See the note on the other call.
		if err := r.ParseMultipartForm(MaxMultiPartSize); err != nil {
			return ReqContextData{}, fmt.Errorf("error parsing multipart form: %w", err)
		}
	} else {
		if err := r.ParseForm(); err != nil {
			return ReqContextData{}, fmt.Errorf("error parsing form: %w", err)
		}
	}

	return ReqContextData{
		Model:     r.FormValue("model"),
		Streaming: r.FormValue("stream") == "true",
		ApiKey:    apiKey,
		Metadata:  make(map[string]string),
	}, nil
}

// StripAuthHeaders deletes the request headers ExtractAPIKey reads a client
// credential from, so a proxied request does not hand the client's key to an
// upstream.
func StripAuthHeaders(h http.Header) {
	h.Del("Authorization")
	h.Del("X-Api-Key")
}

// IsInformationalStatus reports whether status is an interim 1xx code, such as
// the 100 Continue "Expect: 100-continue" requests receive before the real
// response. Recorders must forward it without treating it as the final status.
func IsInformationalStatus(status int) bool {
	return status >= 100 && status < 200
}

// extractAPIKey pulls a candidate API key from the request, preferring Basic,
// then Bearer, then x-api-key.
func ExtractAPIKey(r *http.Request) string {
	key, _ := ExtractAPIKeyWithSource(r)
	return key
}

// KeySource says where ExtractAPIKey found a request's API key.
type KeySource int

const (
	KeySourceNone   KeySource = iota
	KeySourceBasic            // Authorization: Basic, password field
	KeySourceBearer           // Authorization: Bearer
	KeySourceHeader           // x-api-key
)

// ExtractAPIKeyWithSource is ExtractAPIKey that also reports where the key
// came from. An empty key has KeySourceNone.
func ExtractAPIKeyWithSource(r *http.Request) (string, KeySource) {
	var bearerKey, basicKey string
	if auth := r.Header.Get("Authorization"); auth != "" {
		scheme, credentials, ok := strings.Cut(auth, " ")
		if ok {
			switch strings.ToLower(scheme) {
			case "bearer":
				bearerKey = credentials
			case "basic":
				if decoded, err := base64.StdEncoding.DecodeString(credentials); err == nil {
					if parts := strings.SplitN(string(decoded), ":", 2); len(parts) == 2 {
						basicKey = parts[1] // password field is the API key
					}
				}
			}
		}
	}

	switch {
	case basicKey != "":
		return basicKey, KeySourceBasic
	case bearerKey != "":
		return bearerKey, KeySourceBearer
	}
	if key := r.Header.Get("x-api-key"); key != "" {
		return key, KeySourceHeader
	}
	return "", KeySourceNone
}
