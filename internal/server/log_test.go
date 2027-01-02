package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
)

func TestServer_NewLoggers(t *testing.T) {
	tests := []struct {
		logToStdout string
		want        []string // lines expected in the combined log
		notWant     []string
	}{
		{config.LogToStdoutProxy, []string{"PROXYLINE"}, []string{"UPSTREAMLINE", "HTTPLINE"}},
		{config.LogToStdoutUpstream, []string{"UPSTREAMLINE"}, []string{"PROXYLINE", "HTTPLINE"}},
		{config.LogToStdoutBoth, []string{"PROXYLINE", "UPSTREAMLINE", "HTTPLINE"}, nil},
		{config.LogToStdoutNone, nil, []string{"PROXYLINE", "UPSTREAMLINE", "HTTPLINE"}},
		{"proxy,http", []string{"PROXYLINE", "HTTPLINE"}, []string{"UPSTREAMLINE"}},
		{"upstream, http", []string{"UPSTREAMLINE", "HTTPLINE"}, []string{"PROXYLINE"}},
	}
	for _, tt := range tests {
		t.Run(tt.logToStdout, func(t *testing.T) {
			logs, err := NewLoggers(tt.logToStdout)
			if err != nil {
				t.Fatal(err)
			}
			logs.ProxyLogs.Info("PROXYLINE")
			logs.UpstreamLogs.Info("UPSTREAMLINE")
			logs.HttpLogs.Info("HTTPLINE")

			h := string(logs.MuxLogs.GetHistory())
			for _, line := range tt.want {
				if !strings.Contains(h, line) {
					t.Errorf("combined log missing %s: %q", line, h)
				}
			}
			for _, line := range tt.notWant {
				if strings.Contains(h, line) {
					t.Errorf("combined log should not contain %s: %q", line, h)
				}
			}
		})
	}

	if _, err := NewLoggers("proxy,bogus"); err == nil {
		t.Error("expected an error for an invalid logToStdout value")
	}
}

func TestServer_HandleLogs_Plain(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.logs.MuxLogs.Write([]byte("a log line"))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/logs", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain" {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
	if w.Body.String() != "a log line" {
		t.Errorf("body = %q", w.Body.String())
	}
}

func TestServer_GetLogger(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	for id, want := range map[string]*logmon.Monitor{
		"":         s.logs.MuxLogs,
		"proxy":    s.logs.ProxyLogs,
		"upstream": s.logs.UpstreamLogs,
		"http":     s.logs.HttpLogs,
	} {
		if got, err := s.getLogger(id); err != nil || got != want {
			t.Errorf("getLogger(%q) = %p, %v; want %p", id, got, err, want)
		}
	}
	if _, err := s.getLogger("bogus"); err == nil {
		t.Error("getLogger(\"bogus\") should fail")
	}
}

// TestServer_RequestLogGoesToHTTPStream checks that access log lines are
// written to the http stream and not the proxy stream.
func TestServer_RequestLogGoesToHTTPStream(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", nil))

	if h := string(s.logs.HttpLogs.GetHistory()); !strings.Contains(h, `"GET /health HTTP/1.1" 200`) {
		t.Errorf("http log missing request line: %q", h)
	}
	if h := string(s.logs.ProxyLogs.GetHistory()); strings.Contains(h, "/health") {
		t.Errorf("proxy log should not contain request line: %q", h)
	}
}

func TestServer_HandleLogs_HTMLRedirect(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	req := httptest.NewRequest(http.MethodGet, "/logs", nil)
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", w.Code)
	}
	if got := w.Header().Get("Location"); got != "ui/" {
		t.Errorf("Location = %q, want ui/", got)
	}
}

func TestServer_ClientIP(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*http.Request)
		want  string
	}{
		{"remote addr", func(r *http.Request) { r.RemoteAddr = "10.0.0.5:1234" }, "10.0.0.5"},
		{"x-forwarded-for", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "1.2.3.4, 5.6.7.8")
		}, "1.2.3.4"},
		{"x-real-ip", func(r *http.Request) { r.Header.Set("X-Real-IP", "9.9.9.9") }, "9.9.9.9"},
		{"x-forwarded-for whitespace-only first entry falls back to x-real-ip", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "   , 5.6.7.8")
			r.Header.Set("X-Real-IP", "9.9.9.9")
		}, "9.9.9.9"},
		{"x-forwarded-for empty first entry falls back to remote addr", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", ",5.6.7.8")
			r.RemoteAddr = "10.0.0.9:1234"
		}, "10.0.0.9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = ""
			c.setup(r)
			if got := clientIP(r); got != c.want {
				t.Errorf("clientIP() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestServer_RequestLogMiddleware(t *testing.T) {
	proxylog := logmon.NewWriter(io.Discard)
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte("hello"))
	})
	mw := CreateRequestLogMiddleware(proxylog)

	t.Run("logs request", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.RemoteAddr = "192.168.1.1:5000"
		mw(final).ServeHTTP(httptest.NewRecorder(), r)

		line := string(proxylog.GetHistory())
		for _, want := range []string{"192.168.1.1", "POST /v1/chat/completions", "201", "5"} {
			if !strings.Contains(line, want) {
				t.Errorf("log line %q missing %q", line, want)
			}
		}
	})

	for _, path := range []string{"/wol-health", "/api/performance", "/metrics"} {
		t.Run("skips "+path, func(t *testing.T) {
			skipLog := logmon.NewWriter(io.Discard)
			skipMW := CreateRequestLogMiddleware(skipLog)
			skipMW(final).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
			if len(skipLog.GetHistory()) != 0 {
				t.Errorf("%s should not be logged; got %q", path, skipLog.GetHistory())
			}
		})
	}
}

// TestServer_RequestLogMiddleware_ClientClosed covers #1029: a client that
// hangs up before anything is written (e.g. during a cold model load) used to
// be logged as the seeded 200, hiding aborted requests from status-code
// monitoring. It must be logged as 499 instead — but only when no response had
// started.
func TestServer_RequestLogMiddleware_ClientClosed(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    string
		notWant string
	}{
		{
			// The cold-load cancellation branches in baseRouter.ServeHTTP:
			// they return without touching the ResponseWriter.
			name:    "no response written is logged as 499",
			handler: func(w http.ResponseWriter, r *http.Request) {},
			want:    "499 0",
			notWant: "200 0",
		},
		{
			// A response already on the wire keeps the status the client
			// actually received, even though it hung up mid-stream.
			name: "response already started keeps its status",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("partial"))
			},
			want:    "200 7",
			notWant: "499",
		},
		{
			// An implicit 200 from a bare Write counts as started too.
			name: "implicit 200 from Write keeps its status",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("partial"))
			},
			want:    "200 7",
			notWant: "499",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			proxylog := logmon.NewWriter(io.Discard)
			ctx, cancel := context.WithCancel(context.Background())
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
			r.RemoteAddr = "192.168.1.1:5000"
			// The client goes away while the handler is still waiting.
			cancel()

			CreateRequestLogMiddleware(proxylog)(c.handler).ServeHTTP(httptest.NewRecorder(), r)

			line := string(proxylog.GetHistory())
			if !strings.Contains(line, c.want) {
				t.Errorf("log line %q missing %q", line, c.want)
			}
			if strings.Contains(line, c.notWant) {
				t.Errorf("log line %q should not contain %q", line, c.notWant)
			}
		})
	}

	// A streaming handler can commit the implicit 200 by flushing alone. The
	// client has started receiving that response, so a later disconnect must
	// not rewrite the log line to 499.
	t.Run("cancellation after Flush keeps the flushed status", func(t *testing.T) {
		proxylog := logmon.NewWriter(io.Discard)
		ctx, cancel := context.WithCancel(context.Background())
		r := httptest.NewRequest(http.MethodGet, "/logs/stream", nil).WithContext(ctx)
		r.RemoteAddr = "192.168.1.1:5000"

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Establish the stream, then the client goes away mid-stream.
			w.(http.Flusher).Flush()
			cancel()
		})
		CreateRequestLogMiddleware(proxylog)(handler).ServeHTTP(httptest.NewRecorder(), r)

		line := string(proxylog.GetHistory())
		if !strings.Contains(line, "200 0") {
			t.Errorf("log line %q should keep the flushed 200", line)
		}
		if strings.Contains(line, "499") {
			t.Errorf("log line %q must not report 499 after a flushed response", line)
		}
	})

	// base.go calls SendError after the loading stream has already sent its
	// 200 (shutdown, or a dispatch error). net/http drops that second header,
	// so the client keeps the 200 and the log must report what it received.
	t.Run("WriteHeader after a started response keeps the first status", func(t *testing.T) {
		proxylog := logmon.NewWriter(io.Discard)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.RemoteAddr = "192.168.1.1:5000"

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("data: loading\n\n"))
			// Something fails after the stream has started.
			w.WriteHeader(http.StatusInternalServerError)
		})

		rec := httptest.NewRecorder()
		CreateRequestLogMiddleware(proxylog)(handler).ServeHTTP(rec, r)

		if rec.Code != http.StatusOK {
			t.Fatalf("client received %d, want %d", rec.Code, http.StatusOK)
		}
		if line := string(proxylog.GetHistory()); !strings.Contains(line, "200 15") {
			t.Errorf("log line %q should report the 200 the client received", line)
		}
	})

	t.Run("live client keeps the seeded 200", func(t *testing.T) {
		proxylog := logmon.NewWriter(io.Discard)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.RemoteAddr = "192.168.1.1:5000"
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})

		CreateRequestLogMiddleware(proxylog)(handler).ServeHTTP(httptest.NewRecorder(), r)

		if line := string(proxylog.GetHistory()); !strings.Contains(line, "200 0") {
			t.Errorf("log line %q should report 200 for a connected client", line)
		}
	})

	t.Run("cancellation after Hijack keeps 101", func(t *testing.T) {
		proxylog := logmon.NewWriter(io.Discard)
		ctx, cancel := context.WithCancel(context.Background())
		r := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil).WithContext(ctx)
		r.RemoteAddr = "192.168.1.1:5000"

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("Hijack() error = %v", err)
				return
			}
			_ = conn.Close()
			cancel()
		})
		CreateRequestLogMiddleware(proxylog)(handler).ServeHTTP(&hijackTestRecorder{ResponseRecorder: httptest.NewRecorder()}, r)

		line := string(proxylog.GetHistory())
		if !strings.Contains(line, `"GET /v1/realtime HTTP/1.1" 101 0`) {
			t.Errorf("log line %q should report 101 after Hijack", line)
		}
		if strings.Contains(line, "499") {
			t.Errorf("log line %q must not report 499 after a hijacked upgrade", line)
		}
	})

	t.Run("Hijack after WriteHeader keeps the first status", func(t *testing.T) {
		proxylog := logmon.NewWriter(io.Discard)
		r := httptest.NewRequest(http.MethodConnect, "/tunnel", nil)
		r.RemoteAddr = "192.168.1.1:5000"

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("Hijack() error = %v", err)
				return
			}
			_ = conn.Close()
		})
		CreateRequestLogMiddleware(proxylog)(handler).ServeHTTP(&hijackTestRecorder{ResponseRecorder: httptest.NewRecorder()}, r)

		line := string(proxylog.GetHistory())
		if !strings.Contains(line, `"CONNECT /tunnel HTTP/1.1" 200 0`) {
			t.Errorf("log line %q should keep committed 200 after Hijack", line)
		}
	})

	t.Run("failed Hijack leaves status uncommitted", func(t *testing.T) {
		proxylog := logmon.NewWriter(io.Discard)
		ctx, cancel := context.WithCancel(context.Background())
		r := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil).WithContext(ctx)
		r.RemoteAddr = "192.168.1.1:5000"

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, _, err := w.(http.Hijacker).Hijack(); err == nil {
				t.Errorf("Hijack() error = nil, want error")
			}
			cancel()
		})
		CreateRequestLogMiddleware(proxylog)(handler).ServeHTTP(&hijackTestRecorder{
			ResponseRecorder: httptest.NewRecorder(),
			err:              errors.New("hijack failed"),
		}, r)

		line := string(proxylog.GetHistory())
		if !strings.Contains(line, `"GET /v1/realtime HTTP/1.1" 499 0`) {
			t.Errorf("log line %q should report 499 when Hijack fails and client cancels", line)
		}

		// Without cancellation, a failed Hijack must not overwrite status or block a later WriteHeader.
		proxylog2 := logmon.NewWriter(io.Discard)
		r2 := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
		r2.RemoteAddr = "192.168.1.1:5000"
		handler2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, _, err := w.(http.Hijacker).Hijack(); err == nil {
				t.Errorf("Hijack() error = nil, want error")
			}
			w.WriteHeader(http.StatusBadGateway)
		})
		CreateRequestLogMiddleware(proxylog2)(handler2).ServeHTTP(&hijackTestRecorder{
			ResponseRecorder: httptest.NewRecorder(),
			err:              errors.New("hijack failed"),
		}, r2)
		if line2 := string(proxylog2.GetHistory()); !strings.Contains(line2, `"GET /v1/realtime HTTP/1.1" 502 0`) {
			t.Errorf("log line %q should report 502 after failed Hijack", line2)
		}
	})

	t.Run("non-hijacker leaves status uncommitted", func(t *testing.T) {
		proxylog := logmon.NewWriter(io.Discard)
		ctx, cancel := context.WithCancel(context.Background())
		r := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil).WithContext(ctx)
		r.RemoteAddr = "192.168.1.1:5000"

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, _, err := w.(http.Hijacker).Hijack(); err == nil {
				t.Errorf("Hijack() error = nil, want unsupported error")
			}
			cancel()
		})
		CreateRequestLogMiddleware(proxylog)(handler).ServeHTTP(httptest.NewRecorder(), r)

		line := string(proxylog.GetHistory())
		if !strings.Contains(line, `"GET /v1/realtime HTTP/1.1" 499 0`) {
			t.Errorf("log line %q should report 499 when underlying ResponseWriter is not an http.Hijacker", line)
		}

		proxylog2 := logmon.NewWriter(io.Discard)
		r2 := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
		r2.RemoteAddr = "192.168.1.1:5000"
		handler2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, _, err := w.(http.Hijacker).Hijack(); err == nil {
				t.Errorf("Hijack() error = nil, want unsupported error")
			}
			w.WriteHeader(http.StatusBadGateway)
		})
		CreateRequestLogMiddleware(proxylog2)(handler2).ServeHTTP(httptest.NewRecorder(), r2)
		if line2 := string(proxylog2.GetHistory()); !strings.Contains(line2, `"GET /v1/realtime HTTP/1.1" 502 0`) {
			t.Errorf("log line %q should report 502 when underlying ResponseWriter is not an http.Hijacker", line2)
		}
	})
}

type hijackTestRecorder struct {
	*httptest.ResponseRecorder
	err error
}

func (h *hijackTestRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h.err != nil {
		return nil, nil, h.err
	}
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, bufio.NewReadWriter(bufio.NewReader(c1), bufio.NewWriter(c1)), nil
}

// TestServer_RequestLogMiddleware_WebSocketUpgrade verifies that the access-log
// middleware (which wraps responses in statusRecorder) does not break websocket
// upgrades proxied through httputil.ReverseProxy. ReverseProxy requires the
// ResponseWriter to implement http.Hijacker to take over the connection; if
// statusRecorder does not forward Hijack, the upgrade is refused with 502.
func TestServer_RequestLogMiddleware_WebSocketUpgrade(t *testing.T) {
	// Upstream: complete the upgrade handshake then echo bytes back. This
	// stands in for an upstream that speaks websocket; ReverseProxy only cares
	// about the 101 response and then copies raw bytes both ways.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("upstream ResponseWriter is not an http.Hijacker")
			return
		}
		conn, brw, err := hj.Hijack()
		if err != nil {
			t.Errorf("upstream hijack: %v", err)
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		brw.Flush()
		// Echo whatever the client sends.
		buf := make([]byte, 64)
		n, err := brw.Read(buf)
		if err != nil {
			return
		}
		brw.Write(buf[:n])
		brw.Flush()
	}))
	defer upstream.Close()

	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}

	// Front server: ReverseProxy wrapped in the access-log middleware, which is
	// the production statusRecorder-wrapped path.
	httplog := logmon.NewWriter(io.Discard)
	proxy := httputil.NewSingleHostReverseProxy(upstreamURL)
	mw := CreateRequestLogMiddleware(httplog)
	logged := make(chan struct{})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(logged)
		mw(proxy).ServeHTTP(w, r)
	}))
	defer front.Close()

	frontURL, err := url.Parse(front.URL)
	if err != nil {
		t.Fatalf("parse front URL: %v", err)
	}

	conn, err := net.DialTimeout("tcp", frontURL.Host, 5*time.Second)
	if err != nil {
		t.Fatalf("dial front: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	req := "GET / HTTP/1.1\r\n" +
		"Host: " + frontURL.Host + "\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n" +
		"\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("websocket upgrade failed: status line = %q, want 101 Switching Protocols", strings.TrimSpace(statusLine))
	}

	// Drain the rest of the response headers.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}

	// Verify bytes flow through the hijacked connection.
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(br, echo); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(echo) != "ping" {
		t.Errorf("echo = %q, want %q", echo, "ping")
	}

	_ = conn.Close()
	select {
	case <-logged:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for access-log middleware to finish")
	}

	if line := string(httplog.GetHistory()); !strings.Contains(line, `"GET / HTTP/1.1" 101 `) {
		t.Errorf("access log = %q, want status 101 for upgraded websocket", line)
	}
}

// flushSignal is a ResponseRecorder that reports its first Flush, when a
// streaming handler commits its headers.
type flushSignal struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
	once    sync.Once
	mu      sync.Mutex
}

func (f *flushSignal) Flush() {
	f.mu.Lock()
	f.ResponseRecorder.Flush()
	f.mu.Unlock()
	f.once.Do(func() { close(f.flushed) })
}

func (f *flushSignal) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ResponseRecorder.Write(p)
}

// body returns what has been written so far, safely while the handler runs.
func (f *flushSignal) body() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Body.String()
}

// TestServer_LogStreamSendsHeadersBeforeData pins that a log stream commits
// its response at once, even with no history to send, so a client knows the
// stream is open before the log has a new line.
func TestServer_LogStreamSendsHeadersBeforeData(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader("apiKeys: [the-key]\n"))
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
	ctx, stop := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, "/logs/stream/upstream?no-history", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer the-key")
	w := &flushSignal{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(w, r)
	}()
	select {
	case <-w.flushed:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream sent no headers before its first log line")
	}
	// A line logged as soon as the stream is open reaches the client.
	s.logs.UpstreamLogs.Info("first line after open")
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(w.body(), "first line after open") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-done
	if w.Code != http.StatusOK {
		t.Errorf("status %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), "first line after open") {
		t.Errorf("the first line logged after the stream opened never arrived; got %q", w.Body.String())
	}
}
