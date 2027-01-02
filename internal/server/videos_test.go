package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
		if u.truncate.Load() {
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(files["video.mp4"][:100])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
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

// Keep the old row visible while its final poll unwinds after replacement.
type delayedPollJob struct {
	id              string
	polling, finish chan struct{}
}

func (j *delayedPollJob) ID() string                           { return j.id }
func (j *delayedPollJob) Model() string                        { return "video" }
func (j *delayedPollJob) Wait() time.Duration                  { return time.Minute }
func (j *delayedPollJob) Cancel(context.Context) (bool, error) { return true, nil }
func (j *delayedPollJob) Poll(ctx context.Context) (async.Status, error) {
	close(j.polling)
	<-ctx.Done()
	<-j.finish
	return async.Status{}, ctx.Err()
}

func TestServer_CancelReplacedInflightRow(t *testing.T) {
	s, up := newVideoServer(t, 60)
	old := &delayedPollJob{gjson.GetBytes(videoFixture(t, "create.json"), "id").String(), make(chan struct{}), make(chan struct{})}
	release := sync.OnceFunc(func() { close(old.finish) })
	defer release()
	r, lease := router.WithLease(httptest.NewRequest("POST", "/v1/videos", nil))
	s.trackTask(r, openAIVideos, old, async.Status{}, lease, nil)
	select {
	case <-old.polling:
	case <-time.After(4 * time.Second):
		t.Fatal("old job not polling")
	}
	row := inflightVideo(s)
	require.NotNil(t, row)
	path := createVideo(t, s)
	require.Equal(t, path, "/v1/videos/"+old.id)
	w := videoCall(s, "POST", "/api/inflight/"+row.ID+"/cancel", "")

	require.Zero(t, up.deletes.Load())
	require.Equal(t, http.StatusNotFound, w.Code)
	release()
	require.Eventually(t, func() bool {
		rows := s.inflight.Current().Requests
		return len(rows) == 1 && rows[0].Job != nil && rows[0].ID != row.ID
	}, time.Second, 10*time.Millisecond)
	active := inflightVideo(s)
	require.Equal(t, 200, videoCall(s, "POST", "/api/inflight/"+active.ID+"/cancel", "").Code)
	require.EqualValues(t, 1, up.deletes.Load())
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
					_, ok := s.tasks[openAIVideos].Lookup(id)
					tracked <- ok
					return
				}
			}
		}()
		r, lease := router.WithLease(httptest.NewRequest("POST", "/v1/videos", nil))
		s.trackTask(r, openAIVideos, &generationJob{api: openAIVideos, id: id, model: "m", lease: lease}, async.Status{}, lease, nil)
		require.True(t, <-tracked, "listed before it was tracked")
		s.tasks[openAIVideos].Remove(id)
		require.Eventually(t, func() bool { return inflightVideo(s) == nil }, 5*time.Second, time.Millisecond)
	}
}

// Stall the reply to a second download after the original job released its
// model. A new job can now start on the same server and reuse the ID.
type pausedDownload struct {
	*httptest.ResponseRecorder
	started, resume chan struct{}
}

func (w *pausedDownload) Write(b []byte) (int, error) {
	if w.Body.Len() == 0 {
		close(w.started)
		<-w.resume
	}
	return w.ResponseRecorder.Write(b)
}

func TestServer_VideoLateDownloadKeepsReplacement(t *testing.T) {
	s, _ := newVideoServer(t, 60)
	path := createVideo(t, s)
	require.Equal(t, 200, videoCall(s, "GET", path+"/content", "").Code)
	require.Eventually(t, func() bool { return inflightVideo(s) == nil }, time.Second, 10*time.Millisecond)

	w := &pausedDownload{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(w, httptest.NewRequest("GET", path+"/content", nil))
	}()
	resume := sync.OnceFunc(func() { close(w.resume) })
	defer resume()
	select {
	case <-w.started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}
	require.Equal(t, path, createVideo(t, s))
	replacement, ok := s.tasks[openAIVideos].Lookup(strings.TrimPrefix(path, "/v1/videos/"))
	require.True(t, ok)
	resume()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not finish")
	}
	require.Equal(t, http.StatusOK, w.Code)
	select {
	case <-replacement.Done():
		t.Fatal("a late download released the replacement job")
	case <-time.After(300 * time.Millisecond):
	}
	require.Equal(t, http.StatusOK, videoCall(s, "GET", path+"/content", "").Code)
	select {
	case <-replacement.Done():
	case <-time.After(time.Second):
		t.Fatal("the replacement's own download did not release it")
	}
}

func TestServer_GenerationIDsAreScopedByAPI(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
		case "/v1/videos", "/v1/videos/1":
			w.Write([]byte(`{"id":"1","status":"completed"}`))
		case "/v1/videos/1/content":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write([]byte("video"))
		case "/sdcpp/v1/img_gen", "/sdcpp/v1/jobs/1":
			w.Write([]byte(`{"id":"1","status":"queued"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	s := newVideoServerFor(t, 0, upstream.URL)
	const body = `{"model":"video","prompt":"test"}`
	require.Equal(t, 200, videoCall(s, "POST", "/v1/videos", body).Code)
	require.Equal(t, "video", videoCall(s, "GET", "/v1/videos/1/content", "").Body.String())
	// Collecting releases the slot, but the video can still be downloaded.
	require.Eventually(t, func() bool {
		return videoCall(s, "POST", "/sdcpp/v1/img_gen", body).Code == http.StatusOK
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, 200, videoCall(s, "GET", "/sdcpp/v1/jobs/1", "").Code)
	require.Equal(t, "video", videoCall(s, "GET", "/v1/videos/1/content", "").Body.String())
	row := inflightVideo(s)
	require.NotNil(t, row)
	require.Equal(t, "1", row.Job.ID)
	require.Equal(t, 200, videoCall(s, "DELETE", "/v1/videos/1", "").Code)
	require.Equal(t, 404, videoCall(s, "GET", "/v1/videos/1", "").Code)
	require.Equal(t, 200, videoCall(s, "GET", "/sdcpp/v1/jobs/1", "").Code)
}
