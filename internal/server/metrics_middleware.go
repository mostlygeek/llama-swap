package server

import (
	"io"
	"net/http"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/server/exchange"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// CreateMetricsMiddleware returns middleware that records token metrics for
// model-dispatched POST requests. It resolves the model, observes the response
// for token usage and the capture, and files the row once the upstream handler
// returns.
//
// /v1/realtime websocket upgrades are recorded too, once per session when the
// socket closes; see realtime.go.
func CreateMetricsMiddleware(mm *metricsMonitor, cfg config.Config) chain.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			websocket := r.Method == http.MethodGet && swaputil.IsWebSocketUpgrade(r)
			if mm == nil || (r.Method != http.MethodPost && !websocket) {
				next.ServeHTTP(w, r)
				return
			}

			// Determine the model-routed endpoint path. Regular routes are
			// already meterable; /upstream/<model>/<path> is metered only when
			// the remaining path matches a model-dispatched endpoint.
			checkPath := r.URL.Path
			if strings.HasPrefix(r.URL.Path, "/upstream/") {
				var found bool
				_, _, checkPath, found = swaputil.FindModelInPath(cfg, strings.TrimPrefix(r.URL.Path, "/upstream"))
				if !found {
					next.ServeHTTP(w, r)
					return
				}
			}

			task, metered := meteredTask(checkPath)
			if !metered || websocket != (task == hint.TaskRealtime) {
				next.ServeHTTP(w, r)
				return
			}
			// Jobs created through /upstream are not followed, so nothing
			// would tell how they went.
			createsJob := isGenerationCreatePath(checkPath)
			if createsJob && checkPath != r.URL.Path {
				next.ServeHTTP(w, r)
				return
			}

			// Resolve the model now so downstream dispatch hits the context
			// fast path; FetchContext restores the request body for regular
			// routes and extracts the model from the URL for /upstream routes.
			data, err := swaputil.FetchContext(r, cfg)
			if err != nil {
				swaputil.SendError(w, r, swaputil.ErrNoModelInContext)
				return
			}

			// Buffer the request body/headers for capture before dispatch
			// consumes them.
			cf := captureFieldsFor(checkPath)
			var reqBody []byte
			var reqHeaders map[string]string
			capturing := mm.enableCaptures && !canSkipCaptures(r)
			if capturing {
				if cf&captureReqBody != 0 && r.Body != nil {
					if buffered, err := io.ReadAll(r.Body); err == nil {
						reqBody = buffered
						r.Body.Close()
						r.Body = newMemBody(reqBody)
					}
				}
				if cf&captureReqHeaders != 0 {
					reqHeaders = headerMap(r.Header)
					redactHeaders(reqHeaders)
				}
			}

			// Restrict Accept-Encoding to encodings we can decompress so the
			// response body stays parseable. Delete the header when
			// nothing survives filtering: an empty value would be forwarded
			// alongside the transport's own gzip. See #1546.
			if ae := r.Header.Get("Accept-Encoding"); ae != "" {
				if filtered := filterAcceptEncoding(ae); filtered != "" {
					r.Header.Set("Accept-Encoding", filtered)
				} else {
					r.Header.Del("Accept-Encoding")
				}
			}

			// The router or peer proxy fills the hint in while dispatching:
			// where the request went and what kind of server answered it.
			ctx, h := hint.New(r.Context())

			ex := exchange.Wrap(w)
			resp := newResponseObserver(ex, r.URL.Path, h, capturing && cf&captureRespBody != 0)
			var job *jobRow
			if createsJob {
				job = &jobRow{mm: mm, task: task, start: resp.start}
				ctx = withJobRow(ctx, job)
			}
			r = r.WithContext(ctx)
			ex.Attach(resp)
			var session *realtimeSession
			if websocket {
				session = newRealtimeSession()
				ex.AttachConn(session)
			}
			defer observeResponseEnd(func(aborted bool) {
				if aborted {
					ex.MarkAborted()
				}
				// A request abandoned before any response was written must not be
				// filed as a successful (empty-body) metric. See #1029.
				swaputil.MarkClientClosed(ex, r)
				// The job goes on even if the client did not stay for the answer.
				if job.tracked() {
					mm.recordJob(data.ModelID, job, r, resp, cf, reqBody, reqHeaders)
					return
				}
				if websocket && ex.Status() == http.StatusSwitchingProtocols {
					mm.recordRealtime(data.ModelID, task, r, ex, resp.start, session)
					return
				}
				// A refused upgrade (model failed to start, upstream error) is an
				// ordinary failed request.
				mm.record(data.ModelID, task, r, resp, cf, reqBody, reqHeaders)
			})
			// For a websocket this returns when the session ends.
			next.ServeHTTP(ex, r)
		})
	}
}
