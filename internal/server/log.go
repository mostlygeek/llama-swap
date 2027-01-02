package server

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// NewLoggers builds the log streams, copying the ones selected by the
// logToStdout config value to stdout. It accepts "none", "both" (every
// stream), or a comma separated list of "proxy", "upstream" and "http".
func NewLoggers(logToStdout string) (*logmon.Group, error) {
	proxy, upstream, httpLog, err := config.ParseLogToStdout(logToStdout)
	if err != nil {
		return nil, err
	}
	return logmon.NewGroup(os.Stdout, proxy, upstream, httpLog), nil
}

// handleLogs serves the combined log history. HTML clients are
// redirected to the UI.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		redirectRelative(w, "ui/", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Write(s.logs.MuxLogs.GetHistory())
}

// getLogger resolves a log monitor by id. An empty id maps to the combined
// log; "proxy", "upstream" and "http" select a stream; anything else is
// looked up as a model ID.
func (s *Server) getLogger(logMonitorID string) (*logmon.Monitor, error) {
	if logMonitorID == "" {
		return s.logs.MuxLogs, nil
	}
	if log, ok := s.logs.Stream(logmon.StreamID(logMonitorID)); ok {
		return log, nil
	}
	if _, modelID, _, found := swaputil.FindModelInPath(s.cfg, "/"+logMonitorID); found {
		if log, ok := s.local.ProcessLogger(modelID); ok {
			return log, nil
		}
	}
	return nil, fmt.Errorf("invalid logger. Use 'proxy', 'upstream', 'http' or a model's ID")
}

// handleLogStream tails a log monitor: it writes the history then streams live
// log data until the client disconnects or the server shuts down.
func (s *Server) handleLogStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Transfer-Encoding", "chunked")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// prevent nginx from buffering streamed logs
	w.Header().Set("X-Accel-Buffering", "no")

	logMonitorID := strings.TrimPrefix(r.PathValue("logMonitorID"), "/")
	// Strip a query string if it leaked into the path segment.
	if idx := strings.Index(logMonitorID, "?"); idx != -1 {
		logMonitorID = logMonitorID[:idx]
	}

	logger, err := s.getLogger(logMonitorID)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, err.Error())
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	_, skipHistory := r.URL.Query()["no-history"]
	// Keep slow readers independent. Each queued chunk reports any gap
	// immediately before it, in the same format as the monitor.
	type chunk struct {
		data    []byte
		skipped int64
	}
	sendChan := make(chan chunk, 10)
	var mu sync.Mutex
	var dropped int64
	defer s.boundStreamShutdown(w)()
	ctx, cancel := uiSessionStreamContext(r)
	defer cancel()
	history, cancelSub := logger.Subscribe(!skipHistory, func(data []byte) {
		mu.Lock()
		defer mu.Unlock()
		select {
		case sendChan <- chunk{data, dropped}:
			dropped = 0
		case <-ctx.Done():
		default:
			dropped += int64(len(data))
		}
	})
	defer cancelSub()

	// Send the history and the headers only once subscribed, history or
	// not, so a client that sees the stream open gets every line after.
	if len(history) != 0 {
		w.Write(history)
	}
	flusher.Flush()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.shutdownCtx.Done():
			return
		case msg := <-sendChan:
			// A burst can end on a drop, with no later write to report it.
			mu.Lock()
			var trailing int64
			if len(sendChan) == 0 {
				trailing, dropped = dropped, 0
			}
			mu.Unlock()
			if msg.skipped > 0 {
				fmt.Fprintf(w, "\n— %d bytes dropped —\n", msg.skipped)
			}
			w.Write(msg.data)
			if trailing > 0 {
				fmt.Fprintf(w, "\n— %d bytes dropped —\n", trailing)
			}
			flusher.Flush()
		}
	}
}

// requestLogPathSkips lists path prefixes excluded from the access log because
// they are polled frequently and would drown out useful entries.
var requestLogPathSkips = []string{"/wol-health", "/api/performance", "/metrics"}

// statusRecorder wraps an http.ResponseWriter to capture the response status
// code and the number of body bytes written, so the access log can report
// them. Flush is forwarded so streaming handlers (SSE) still work, and Hijack
// is forwarded so httputil.ReverseProxy can upgrade websocket connections.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	size        int
	wroteHeader bool
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter { return sr.ResponseWriter }

func (sr *statusRecorder) WriteHeader(code int) {
	// 1xx interim responses (100 Continue when the client sent Expect:
	// 100-continue) precede the real status. Forward them without recording.
	if swaputil.IsInformationalStatus(code) {
		sr.ResponseWriter.WriteHeader(code)
		return
	}
	// net/http commits the first status and ignores every later one, so the
	// access log has to do the same. Handlers do call WriteHeader after a
	// response has started — a shutdown or dispatch error arriving once the
	// loading stream has already sent its 200 — and recording the second code
	// would report a status the client never received.
	if sr.wroteHeader {
		return
	}
	sr.status = code
	sr.wroteHeader = true
	sr.ResponseWriter.WriteHeader(code)
}

// MarkStatus records code for the access log without writing to the client.
// This is the outermost recorder, so there is nothing further to forward to.
func (sr *statusRecorder) MarkStatus(code int) { sr.status = code }

// WroteHeader reports whether a response status reached the client.
func (sr *statusRecorder) WroteHeader() bool { return sr.wroteHeader }

func (sr *statusRecorder) Write(b []byte) (int, error) {
	// An implicit 200 from net/http still counts as a response the client
	// started receiving, so it must not be overwritten by a late sentinel.
	sr.wroteHeader = true
	n, err := sr.ResponseWriter.Write(b)
	sr.size += n
	return n, err
}

func (sr *statusRecorder) Flush() {
	f, ok := sr.ResponseWriter.(http.Flusher)
	if !ok {
		return
	}
	// Flushing commits net/http's implicit 200 and puts it on the wire, so the
	// client has started receiving a response even if nothing wrote a header.
	sr.wroteHeader = true
	f.Flush()
}

// Hijack forwards to the underlying ResponseWriter so httputil.ReverseProxy can
// take over the connection for websocket upgrades.
func (sr *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := sr.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not support hijacking")
}

// forwardedIP reads the client address from the X-Forwarded-For or
// X-Real-IP headers, preferring X-Forwarded-For's first (left-most) entry.
// ok is false when neither header is set.
func forwardedIP(r *http.Request) (ip string, ok bool) {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if trimmed := strings.TrimSpace(first); trimmed != "" {
			return trimmed, true
		}
	}
	if xr := r.Header.Get("X-Real-IP"); xr != "" {
		if trimmed := strings.TrimSpace(xr); trimmed != "" {
			return trimmed, true
		}
	}
	return "", false
}

// clientIP resolves the originating client address, preferring proxy headers
// over the raw connection address.
func clientIP(r *http.Request) string {
	if ip, ok := forwardedIP(r); ok {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// CreateRequestLogMiddleware returns middleware that records one access-log
// line per request to httplog, in the legacy format:
//
//	clientIP "METHOD PATH PROTO" status bodySize "UA" duration
//
// Frequently-polled health/metrics paths are skipped. The path is captured
// before next runs because /upstream rewrites the request URL in place.
func CreateRequestLogMiddleware(httplog *logmon.Monitor) chain.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, prefix := range requestLogPathSkips {
				if strings.HasPrefix(r.URL.Path, prefix) {
					next.ServeHTTP(w, r)
					return
				}
			}

			start := time.Now()
			ip, method, path, proto, ua := clientIP(r), r.Method, r.URL.Path, r.Proto, r.UserAgent()

			// This is the outermost middleware, so the context here is still
			// the connection's own. Remember it before anything downstream
			// derives a cancellable child, so a request cancelled server-side
			// is not later reported as a client that hung up.
			r = swaputil.WithClientContext(r)

			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			defer observeResponseEnd(func(_ bool) {
				// Cancellation branches (a client hanging up during a cold model
				// load, for one) return without writing anything, which would
				// otherwise be logged as the seeded 200. net/http cancels the
				// request context when the client disconnects or when the
				// top-level ServeHTTP returns; this middleware is inside that
				// call, so a done context here means the client really left.
				// Deriving it once covers every such branch, including ones added
				// later. See #1029.
				swaputil.MarkClientClosed(rec, r)

				httplog.Infof("Request %s \"%s %s %s\" %d %d \"%s\" %v",
					ip, method, path, proto, rec.status, rec.size, ua, time.Since(start))
			})
			next.ServeHTTP(rec, r)
		})
	}
}

// observeResponseEnd lets logging finish when a proxy aborts a response.
// The abort still reaches net/http so a truncated response stays truncated.
func observeResponseEnd(observe func(aborted bool)) {
	switch failure := recover(); failure {
	case nil:
		observe(false)
	case http.ErrAbortHandler:
		observe(true)
		panic(failure)
	default:
		panic(failure)
	}
}
