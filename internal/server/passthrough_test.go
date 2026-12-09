package server

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// A passthrough request with a body that waits for its model must notice a
// client that hangs up, as the model routes do, instead of being forwarded
// once the model is ready. See #1415.
func TestServer_PassthroughNoticesClientGoneWhileWaiting(t *testing.T) {
	for _, target := range []string{
		"/upstream/m1/v1/nothing",
		"/upstream/m1/v1/chat/completions",
		"/comfyui/prompt",
		"/audiocpp/v1/tasks/run",
	} {
		t.Run(target, func(t *testing.T) {
			waiting := make(chan struct{})
			cancelled := make(chan struct{})
			done := make(chan struct{})

			local := newStubRouter([]string{"m1", config.ComfyUIModelID, config.AudioCppModelID}, "")
			// Stands in for the router holding the request while the model
			// swaps in: it gives up when the request context is cancelled.
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				close(waiting)
				select {
				case <-r.Context().Done():
					close(cancelled)
				case <-done:
				}
			}
			s := newTestServer(local, newStubRouter(nil, ""))
			s.cfg = config.Config{Models: map[string]config.ModelConfig{
				"m1":                   {},
				config.ComfyUIModelID:  {},
				config.AudioCppModelID: {},
			}}
			s.routes()

			srv := httptest.NewServer(s)
			defer srv.Close()
			defer close(done)

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			body := `{"prompt":"a cat"}`
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: test\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
				target, len(body), body)

			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("request never reached the router")
			}
			conn.Close()

			select {
			case <-cancelled:
			case <-time.After(2 * time.Second):
				t.Fatal("request context was not cancelled after the client disconnected")
			}
		})
	}
}

func TestServer_PassthroughForwardsBody(t *testing.T) {
	const maxBytes = 16
	for _, tt := range []struct {
		name          string
		body          string
		contentLength int64
	}{
		{"within limit", "small body", 10},
		{"within limit, chunked", "small body", -1},
		{"over limit", strings.Repeat("x", 40), 40},
		{"over limit, chunked", strings.Repeat("y", 40), -1},
		{"exactly at limit, chunked", strings.Repeat("z", maxBytes), -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/upstream/m1/v1/nothing", io.NopCloser(strings.NewReader(tt.body)))
			r.ContentLength = tt.contentLength
			if err := readPassthroughBody(r, maxBytes); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.body {
				t.Errorf("body = %q, want %q", got, tt.body)
			}
			if r.ContentLength != tt.contentLength {
				t.Errorf("ContentLength = %d, want %d", r.ContentLength, tt.contentLength)
			}
		})
	}

	t.Run("no body", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/upstream/m1/", nil)
		if err := readPassthroughBody(r, maxBytes); err != nil {
			t.Fatal(err)
		}
		if r.Body != http.NoBody {
			t.Errorf("Body = %T, want http.NoBody", r.Body)
		}
	})

	t.Run("read error", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/upstream/m1/v1/nothing",
			io.NopCloser(io.MultiReader(bytes.NewReader([]byte("part")), errReader{})))
		if err := readPassthroughBody(r, maxBytes); err == nil {
			t.Error("want the read error")
		}
	})
}

// Bodies that need no read to notice a hangup are left to stream: an HTTP/2
// body, and one the metrics middleware already read for a capture.
func TestServer_PassthroughLeavesBodyUnread(t *testing.T) {
	t.Run("HTTP/2", func(t *testing.T) {
		body := io.NopCloser(strings.NewReader("streamed"))
		r := httptest.NewRequest(http.MethodPost, "/upstream/m1/v1/nothing", body)
		r.ProtoMajor, r.ProtoMinor, r.Proto = 2, 0, "HTTP/2.0"
		if err := readPassthroughBody(r, 16); err != nil {
			t.Fatal(err)
		}
		if r.Body != body {
			t.Errorf("Body = %T, want the original body", r.Body)
		}
	})

	t.Run("already in memory", func(t *testing.T) {
		body := newMemBody([]byte("captured"))
		r := httptest.NewRequest(http.MethodPost, "/upstream/m1/v1/chat/completions", body)
		if err := readPassthroughBody(r, 16); err != nil {
			t.Fatal(err)
		}
		if r.Body != io.ReadCloser(body) {
			t.Errorf("Body = %T, want the captured body", r.Body)
		}
	})
}

// HTTP/2 cancels a stream its client gives up on with its body still unread,
// so such a request reaches the router before its body is sent and is still
// cancelled while it waits.
func TestServer_PassthroughHTTP2NoticesClientGoneWhileWaiting(t *testing.T) {
	waiting := make(chan struct{})
	cancelled := make(chan struct{})
	done := make(chan struct{})

	local := newStubRouter([]string{"m1"}, "")
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("request used %s, want HTTP/2", r.Proto)
		}
		close(waiting)
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-done:
		}
	}
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{"m1": {}}}
	s.routes()

	srv := httptest.NewUnstartedServer(s)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	defer close(done)

	// The body is never finished, so reading it would block until the
	// client gives up.
	pr, pw := io.Pipe()
	defer pw.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/upstream/m1/v1/nothing", pr)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if resp, err := srv.Client().Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	go pw.Write([]byte(`{"prompt":`))

	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("request never reached the router")
	}
	cancel()

	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("request context was not cancelled after the client gave up")
	}
}

// A paused server refuses a passthrough request without waiting for its body.
func TestServer_PassthroughPausedRefusesBeforeReadingBody(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "")
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		t.Error("a paused request reached the router")
	}
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{"m1": {}}}
	s.routes()
	s.pause.set(true)

	srv := httptest.NewServer(s)
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Only part of the announced body is sent. It is announced as 1 MiB because
	// net/http itself reads the rest of a smaller unread body before it writes
	// the response.
	fmt.Fprintf(conn, "POST /upstream/m1/v1/nothing HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\npart", 1<<20)

	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response while the body was incomplete: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusServiceUnavailable)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
