package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/server/async"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// videoUpstream answers /v1/videos with responses captured from a real server.
type videoUpstream struct {
	*httptest.Server
	status atomic.Pointer[string]

	refuseDelete atomic.Bool
	truncate     atomic.Bool
	emptyContent atomic.Bool
	key          atomic.Pointer[string]
	deletes      atomic.Int32
	onDelete     func() // called before DELETE is answered
	gone         atomic.Bool
}

func videoFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "cmd", "fake-model", "testdata", "videos", name))
	require.NoError(t, err)
	return b
}

func newVideoUpstream(t *testing.T) *videoUpstream {
	t.Helper()
	u := &videoUpstream{}
	u.set("in_progress")
	files := map[string][]byte{}
	for _, name := range []string{"create.json", "in_progress.json", "completed.json", "deleted.json", "video.mp4"} {
		files[name] = videoFixture(t, name)
	}
	send := func(w http.ResponseWriter, name string) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if strings.HasSuffix(name, ".mp4") {
			w.Header().Set("Content-Type", "video/mp4")
		}
		w.Write(files[name])
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /v1/videos", func(w http.ResponseWriter, r *http.Request) {
		if u.truncate.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.Write(files["create.json"][:20])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		send(w, "create.json")
	})
	mux.HandleFunc("GET /v1/videos/{id}", func(w http.ResponseWriter, r *http.Request) {
		if u.gone.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		send(w, *u.status.Load()+".json")
	})
	mux.HandleFunc("GET /v1/videos/{id}/content", func(w http.ResponseWriter, r *http.Request) {
		if u.emptyContent.Load() {
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			return
		}
		if u.truncate.Load() {
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(files["video.mp4"][:100])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		if r.Header.Get("Range") != "" {
			http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(files["video.mp4"]))
			return
		}
		send(w, "video.mp4")
	})
	mux.HandleFunc("DELETE /v1/videos/{id}", func(w http.ResponseWriter, r *http.Request) {
		if u.refuseDelete.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		u.deletes.Add(1)
		if u.onDelete != nil {
			u.onDelete()
		}
		send(w, "deleted.json")
	})
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key := u.key.Load(); key != nil && r.URL.Path != "/health" && r.Header.Get("Authorization")+r.Header.Get("X-Api-Key") != *key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *videoUpstream) set(status string) { u.status.Store(&status) }

// newVideoServer runs two models that cannot be loaded together: "video", with
// the video API and room for one job, and "other".
func newVideoServer(t *testing.T, wait int) (*Server, *videoUpstream) {
	t.Helper()
	upstream := newVideoUpstream(t)
	return newVideoServerFor(t, wait, upstream.URL), upstream
}

func newVideoServerFor(t *testing.T, wait int, upstreamURL string) *Server {
	t.Helper()
	name := fmt.Sprintf("simple-responder_%s_%s", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name = "simple-responder.exe"
	}
	binary, err := filepath.Abs(filepath.Join("..", "..", "build", name))
	require.NoError(t, err)
	if _, err := os.Stat(binary); os.IsNotExist(err) {
		t.Skip("run make simple-responder to test real processes")
	}

	cfg, err := config.LoadConfigFromReader(strings.NewReader(fmt.Sprintf(`
models:
  video: {cmd: "x --port ${PORT}", aliases: [video-alias], concurrencyLimit: 1, async: {wait: %d}}
  other: {cmd: "x --port ${PORT}"}
`, wait)))
	require.NoError(t, err)
	for id, model := range cfg.Models {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port
		require.NoError(t, listener.Close())
		model.Cmd = fmt.Sprintf("%q -port %d -silent", filepath.ToSlash(binary), port)
		model.Proxy = fmt.Sprintf("http://127.0.0.1:%d", port)
		if id == "video" {
			model.Proxy = upstreamURL
		}
		cfg.Models[id] = model
	}

	st, err := sqlite.New("", "")
	require.NoError(t, err)
	s, err := New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, s.Shutdown(3*time.Second))
		st.Close()
	})
	return s
}

func videoCall(s *Server, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func createVideo(t *testing.T, s *Server) (path string) {
	t.Helper()
	w := videoCall(s, "POST", "/v1/videos", `{"model":"video-alias","prompt":"a red ball"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, string(videoFixture(t, "create.json")), w.Body.String())
	return "/v1/videos/" + gjson.Get(w.Body.String(), "id").String()
}

// requestOther asks for the other model and returns a channel that closes once
// it answered.
func requestOther(t *testing.T, s *Server) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w := videoCall(s, "POST", "/v1/chat/completions", `{"model":"other","messages":[]}`)
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}()
	return done
}

func assertBlocked(t *testing.T, s *Server, other <-chan struct{}) {
	t.Helper()
	select {
	case <-other:
		t.Fatal("swapped while the video job needed its model")
	case <-time.After(300 * time.Millisecond):
	}
	assert.Equal(t, process.StateReady, s.local.RunningModels()["video"])
}

func assertSwapped(t *testing.T, s *Server, other <-chan struct{}) {
	t.Helper()
	select {
	case <-other:
	case <-time.After(10 * time.Second):
		t.Fatal("did not swap after the video job ended")
	}
	assert.NotContains(t, s.local.RunningModels(), "video")
}

func TestServer_VideoBlocksSwapUntilDownloaded(t *testing.T) {
	s, upstream := newVideoServer(t, 60)
	path := createVideo(t, s)
	other := requestOther(t, s)
	assertBlocked(t, s, other)

	w := videoCall(s, "GET", path, "")
	assert.JSONEq(t, string(videoFixture(t, "in_progress.json")), w.Body.String(), "status is readable while a swap waits")

	upstream.set("completed")
	time.Sleep(2500 * time.Millisecond) // the tracker polls every 2s
	assert.Equal(t, http.StatusOK, videoCall(s, "GET", path+"/content?variant=thumbnail", "").Code)
	assertBlocked(t, s, other)

	w = videoCall(s, "GET", path+"/content", "")
	assert.Equal(t, videoFixture(t, "video.mp4"), w.Body.Bytes())
	assertSwapped(t, s, other)

	w = videoCall(s, "GET", path, "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.NotContains(t, s.local.RunningModels(), "video", "asking about a lost job must not load its model")
}

func TestServer_VideoWaitExpires(t *testing.T) {
	s, upstream := newVideoServer(t, 1)
	createVideo(t, s)
	other := requestOther(t, s)
	assertBlocked(t, s, other)
	upstream.set("completed")
	assertSwapped(t, s, other)
}

func TestServer_VideoWaitZero(t *testing.T) {
	s, upstream := newVideoServer(t, 0)
	path := createVideo(t, s)
	upstream.set("completed")
	require.Eventually(t, func() bool { return inflightVideo(s).Job.State == "completed" }, 5*time.Second, 50*time.Millisecond)
	other := requestOther(t, s)
	assertBlocked(t, s, other)

	assert.Equal(t, http.StatusOK, videoCall(s, "GET", path+"/content", "").Code)
	assertSwapped(t, s, other)
}

func TestServer_VideoWaitZeroEndsOnUnload(t *testing.T) {
	s, upstream := newVideoServer(t, 0)
	createVideo(t, s)
	upstream.set("completed")
	require.Eventually(t, func() bool { return inflightVideo(s).Job.State == "completed" }, 5*time.Second, 50*time.Millisecond)

	s.local.Unload(time.Second, "video")
	require.Eventually(t, func() bool { return inflightVideo(s) == nil }, 5*time.Second, 50*time.Millisecond)
	createVideo(t, s) // needs the only concurrency slot
}

func TestServer_VideoDeleteUnblocksSwap(t *testing.T) {
	s, _ := newVideoServer(t, 60)
	path := createVideo(t, s)
	other := requestOther(t, s)
	assertBlocked(t, s, other)

	w := videoCall(s, "DELETE", path, "")
	assert.JSONEq(t, string(videoFixture(t, "deleted.json")), w.Body.String())
	assertSwapped(t, s, other)
}

func TestServer_VideoUnloadEndsJob(t *testing.T) {
	s, _ := newVideoServer(t, 60)
	path := createVideo(t, s)
	s.local.Unload(time.Second, "video")
	assert.Equal(t, http.StatusNotFound, videoCall(s, "GET", path, "").Code)
	assert.Empty(t, s.local.RunningModels())
	assertSwapped(t, s, requestOther(t, s))
}

func TestServer_VideoUnknown(t *testing.T) {
	s := newTestServer(newStubRouter([]string{"m"}, "ok"), newStubRouter([]string{"peer-model"}, "ok"))
	t.Cleanup(func() { s.tasks.Close(); s.store.Close() })
	assert.Equal(t, http.StatusNotFound, videoCall(s, "GET", "/v1/videos/nope", "").Code)
	assert.Equal(t, http.StatusNotFound, videoCall(s, "POST", "/v1/videos", `{"model":"peer-model","prompt":"p"}`).Code)

	w := videoCall(s, "POST", "/v1/videos", `{"model":"m","prompt":"p"}`)
	assert.Equal(t, "ok", w.Body.String(), "a response that is not a job passes through")
}

// inflightVideo returns the job's row in the in-flight list.
func inflightVideo(s *Server) *swaputil.InflightRequestEntry {
	for _, entry := range s.inflight.Current().Requests {
		if entry.Job != nil {
			return &entry
		}
	}
	return nil
}

func TestServer_VideoInflightCancel(t *testing.T) {
	s, upstream := newVideoServer(t, 60)
	path := createVideo(t, s)
	other := requestOther(t, s)
	assertBlocked(t, s, other)

	row := inflightVideo(s)
	require.NotNil(t, row)
	assert.Equal(t, "video", row.Model)
	assert.Equal(t, "/v1/videos", row.ReqPath)
	assert.Equal(t, path, "/v1/videos/"+row.Job.ID)
	assert.Equal(t, "queued", row.Job.State)
	require.Eventually(t, func() bool {
		job := inflightVideo(s).Job
		return job.State == "running" && *job.Progress > 0
	}, 5*time.Second, 50*time.Millisecond, "polling updates the row")

	upstream.refuseDelete.Store(true)
	assert.Equal(t, http.StatusBadGateway, videoCall(s, "POST", "/api/inflight/"+row.ID+"/cancel", "").Code)
	assertBlocked(t, s, other)

	upstream.refuseDelete.Store(false)
	assert.Equal(t, http.StatusOK, videoCall(s, "POST", "/api/inflight/"+row.ID+"/cancel", "").Code)
	assertSwapped(t, s, other)
	assert.EqualValues(t, 1, upstream.deletes.Load())
	assert.Nil(t, inflightVideo(s))
	assert.Equal(t, http.StatusNotFound, videoCall(s, "POST", "/api/inflight/"+row.ID+"/cancel", "").Code)
}

func TestServer_VideoInflightCancelKeepsFinishedVideo(t *testing.T) {
	s, upstream := newVideoServer(t, 60)
	path := createVideo(t, s)
	upstream.set("completed")
	require.Eventually(t, func() bool { return inflightVideo(s).Job.State == "completed" }, 5*time.Second, 50*time.Millisecond)

	assert.Equal(t, http.StatusOK, videoCall(s, "POST", "/api/inflight/"+inflightVideo(s).ID+"/cancel", "").Code)
	require.Eventually(t, func() bool { return inflightVideo(s) == nil }, 5*time.Second, 10*time.Millisecond)
	assert.Zero(t, upstream.deletes.Load())
	assert.Equal(t, http.StatusOK, videoCall(s, "GET", path+"/content", "").Code)
}

func TestServer_VideoUsesConcurrencySlot(t *testing.T) {
	s, _ := newVideoServer(t, 60)
	path := createVideo(t, s)

	create := func() int {
		return videoCall(s, "POST", "/v1/videos", `{"model":"video","prompt":"p"}`).Code
	}
	assert.Equal(t, http.StatusTooManyRequests, create())
	assert.Equal(t, http.StatusOK, videoCall(s, "GET", path, "").Code, "reading a job does not need a slot")

	require.Equal(t, http.StatusOK, videoCall(s, "DELETE", path, "").Code)
	require.Eventually(t, func() bool { return create() == http.StatusOK }, 5*time.Second, 20*time.Millisecond)
}

func TestServer_VideoPollsWithClientCredentials(t *testing.T) {
	for header, value := range map[string]string{"Authorization": "Bearer secret", "X-Api-Key": "secret"} {
		t.Run(header, func(t *testing.T) {
			s, upstream := newVideoServer(t, 60)
			upstream.key.Store(&value)
			r := httptest.NewRequest("POST", "/v1/videos", strings.NewReader(`{"model":"video","prompt":"p"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(header, value)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			require.Eventually(t, func() bool { return inflightVideo(s).Job.State == "running" }, 5*time.Second, 50*time.Millisecond)
			assert.Equal(t, http.StatusOK, videoCall(s, "POST", "/api/inflight/"+inflightVideo(s).ID+"/cancel", "").Code)
			assert.EqualValues(t, 1, upstream.deletes.Load())
		})
	}
}

func TestServer_VideoTruncatedDownloadKeepsModel(t *testing.T) {
	s, upstream := newVideoServer(t, 60)
	path := createVideo(t, s)
	upstream.set("completed")
	require.Eventually(t, func() bool { return inflightVideo(s).Job.State == "completed" }, 5*time.Second, 50*time.Millisecond)
	other := requestOther(t, s)

	// ReverseProxy reports a truncated body only when it runs in a real server.
	front := httptest.NewServer(s)
	defer front.Close()
	download := func() []byte {
		resp, err := http.Get(front.URL + path + "/content")
		require.NoError(t, err)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return body
	}
	upstream.truncate.Store(true)
	assert.Len(t, download(), 100)
	assertBlocked(t, s, other)

	upstream.truncate.Store(false)
	assert.Equal(t, videoFixture(t, "video.mp4"), download())
	assertSwapped(t, s, other)
}

func TestServer_VideoListedJobCanBeCancelled(t *testing.T) {
	s := newTestServer(newStubRouter([]string{"m"}, "ok"), newStubRouter(nil, ""))
	t.Cleanup(func() { s.tasks.Close(); s.store.Close() })
	for i := range 200 {
		id := fmt.Sprintf("video_%d", i)
		tracked := make(chan bool)
		go func() {
			for {
				if row := inflightVideo(s); row != nil && row.Job.ID == id {
					_, ok := s.tasks.Lookup(id)
					tracked <- ok
					return
				}
			}
		}()
		r, lease := router.WithLease(httptest.NewRequest("POST", "/v1/videos", nil))
		s.trackTask(r, &generationJob{api: openAIVideos, id: id, model: "m", lease: lease}, async.Status{}, lease, nil)
		require.True(t, <-tracked, "listed before it was tracked")
		s.tasks.Remove(id)
		require.Eventually(t, func() bool { return inflightVideo(s) == nil }, 5*time.Second, time.Millisecond)
	}
}

func TestServer_VideoShortStatusPoll(t *testing.T) {
	create := videoFixture(t, "create.json")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
		case "/v1/videos":
			w.Write(create)
		case "/v1/videos/chunked":
			io.WriteString(w, `{"status":"failed"}`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		case "/v1/videos/short":
			w.Header().Set("Content-Length", "120")
			io.WriteString(w, `{"status":"failed"}`)
		default:
			io.WriteString(w, `{"status":"in_progress","preview":"`+strings.Repeat("a", 1024)+`"}`)
		}
	}))
	defer upstream.Close()
	s := newVideoServerFor(t, 60, upstream.URL)
	path := createVideo(t, s)
	active, ok := s.lookupGenerationJob(openAIVideos, strings.TrimPrefix(path, "/v1/videos/"))
	require.True(t, ok)
	job := &generationJob{api: openAIVideos, id: "short", lease: active.lease}
	_, err := job.Poll(t.Context())
	assert.Error(t, err, "a complete JSON prefix cannot end the job after a short read")

	job.id = "chunked"
	_, err = job.Poll(t.Context())
	assert.Error(t, err, "a missing final chunk cannot end the job")

	job.id = "normal"
	status, err := job.Poll(t.Context())
	require.NoError(t, err)
	assert.Equal(t, async.Running, status.State)
}

func TestServer_VideoIncompleteCreation(t *testing.T) {
	for _, mode := range []string{"chunked", "length", "malformed", "complete-prefix"} {
		t.Run(mode, func(t *testing.T) {
			var posts atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method != http.MethodPost {
					io.WriteString(w, `{"status":"completed"}`)
					return
				}
				if posts.Add(1) > 1 {
					io.WriteString(w, `{"id":"retry","status":"queued"}`)
					return
				}
				if mode == "length" || mode == "complete-prefix" {
					w.Header().Set("Content-Length", "500")
				}
				if mode == "complete-prefix" {
					io.WriteString(w, `{"id":"lost","status":"completed"}`)
					return
				}
				io.WriteString(w, `{"id":"lost","status":"completed","meta":`)
				if mode == "chunked" {
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				}
			}))
			defer up.Close()
			s := newVideoServerFor(t, 0, up.URL)
			ts := httptest.NewServer(s)
			defer ts.Close()
			c := ts.Client()
			c.Timeout = 3 * time.Second
			send := func() (int, bool, error) {
				resp, err := c.Post(ts.URL+"/v1/videos", "application/json", strings.NewReader(`{"model":"video","prompt":"waves"}`))
				require.NoError(t, err)
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				return resp.StatusCode, json.Valid(body), err
			}
			code, valid, err := send()
			lost := videoCall(s, "GET", "/v1/videos/lost", "").Code
			retry, _, retryErr := send()
			tracked := videoCall(s, "GET", "/v1/videos/retry", "").Code == http.StatusOK
			require.Equal(t, http.StatusBadGateway, code)
			require.NoError(t, err)
			require.True(t, valid)
			require.Equal(t, http.StatusNotFound, lost)
			require.NoError(t, retryErr)
			require.Equal(t, http.StatusOK, retry)
			require.True(t, tracked)
		})
	}
}

func TestServer_EmptyVideoKeepsModel(t *testing.T) {
	s, upstream := newVideoServer(t, 0)
	path := createVideo(t, s) + "/content"
	other := requestOther(t, s)
	upstream.emptyContent.Store(true)
	w := videoCall(s, http.MethodGet, path, "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, w.Body.Bytes())
	assertBlocked(t, s, other)

	upstream.emptyContent.Store(false)
	upstream.set("completed")
	w = videoCall(s, http.MethodGet, path, "")
	require.Equal(t, videoFixture(t, "video.mp4"), w.Body.Bytes())
	assertSwapped(t, s, other)
}

func TestServer_VideoFullRangeReleasesModel(t *testing.T) {
	s, upstream := newVideoServer(t, 0)
	path := createVideo(t, s)
	upstream.set("completed")
	require.Eventually(t, func() bool { return inflightVideo(s).Job.State == "completed" }, 5*time.Second, 50*time.Millisecond)
	front := httptest.NewServer(s)
	defer front.Close()

	download := func(query, span string) []byte {
		req, err := http.NewRequest(http.MethodGet, front.URL+path+"/content"+query, nil)
		require.NoError(t, err)
		req.Header.Set("Range", span)
		resp, err := front.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusPartialContent, resp.StatusCode)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return data
	}

	video := videoFixture(t, "video.mp4")
	other := requestOther(t, s)
	require.Equal(t, video[:100], download("", "bytes=0-99"))
	require.Equal(t, video[100:], download("", "bytes=100-"))
	require.Equal(t, video, download("?variant=thumbnail", "bytes=0-"))
	assertBlocked(t, s, other)
	require.Equal(t, video, download("", "bytes=0-"))
	assertSwapped(t, s, other)
}

func TestServer_VideoIncompleteRange(t *testing.T) {
	for _, tc := range []struct{ span, media string }{
		{"", "video/mp4"},
		{"bytes 0-2/*", "video/mp4"},
		{"bytes 0-3/4", "video/mp4"},
		{"bytes 0-2/4", "video/mp4"},
		{"bytes 1-3/4", "video/mp4"},
		{"bytes 0-2/3", "multipart/byteranges; boundary=foo"},
	} {
		w := &statusWriter{ResponseWriter: httptest.NewRecorder()}
		w.Header().Set("Content-Range", tc.span)
		w.Header().Set("Content-Type", tc.media)
		w.WriteHeader(http.StatusPartialContent)
		_, err := w.Write([]byte("abc"))
		require.NoError(t, err)
		assert.False(t, w.fullDownload(), tc.span)
	}
}
