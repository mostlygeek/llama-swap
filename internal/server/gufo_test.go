package server

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server/exchange"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// gufoUpstream answers the media job routes with responses captured from a
// music job of Gufo 0.45.0.
type gufoUpstream struct {
	*httptest.Server
	status atomic.Pointer[string]
}

func gufoFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "gufo", name))
	require.NoError(t, err)
	return b
}

func newGufoUpstream(t *testing.T) *gufoUpstream {
	t.Helper()
	u := &gufoUpstream{}
	u.set("in_progress")
	files := map[string][]byte{}
	for _, name := range []string{"music_create.json", "music_in_progress.json", "music_completed.json", "music_deleted.json"} {
		files[name] = gufoFixture(t, name)
	}
	id := gjson.GetBytes(files["music_create.json"], "id").String()
	send := func(w http.ResponseWriter, status int, name string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(files[name])
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(http.ResponseWriter, *http.Request) {})
	for _, api := range gufoMediaJobs {
		path := api.createPath
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", path+"/"+id)
			if r.Header.Get("Prefer") == "wait" {
				w.Header().Set("Content-Type", "audio/wav")
				w.Write([]byte("RIFF"))
				return
			}
			send(w, http.StatusAccepted, "music_create.json")
		})
		mux.HandleFunc("GET "+path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
			send(w, http.StatusOK, "music_"+*u.status.Load()+".json")
		})
		mux.HandleFunc("GET "+path+"/{id}/content", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/wav")
			w.Write([]byte("RIFF"))
		})
		mux.HandleFunc("GET "+path+"/{id}/score", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Write([]byte("X:1"))
		})
		mux.HandleFunc("DELETE "+path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
			send(w, http.StatusOK, "music_deleted.json")
		})
	}
	u.Server = httptest.NewServer(mux)
	t.Cleanup(u.Close)
	return u
}

func (u *gufoUpstream) set(status string) { u.status.Store(&status) }

func newGufoServer(t *testing.T) (*Server, *gufoUpstream) {
	t.Helper()
	upstream := newGufoUpstream(t)
	return newVideoServerFor(t, 60, upstream.URL), upstream
}

func createGufoJob(t *testing.T, s *Server, route string) (path string) {
	t.Helper()
	w := videoCall(s, "POST", route, `{"model":"video-alias","prompt":"calm piano"}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	assert.JSONEq(t, string(gufoFixture(t, "music_create.json")), w.Body.String())
	path = route + "/" + gjson.Get(w.Body.String(), "id").String()
	assert.Equal(t, path, w.Header().Get("Location"))
	return path
}

func TestServer_GufoJobBlocksSwapUntilDownloaded(t *testing.T) {
	for _, api := range gufoMediaJobs {
		t.Run(api.createPath, func(t *testing.T) {
			s, upstream := newGufoServer(t)
			path := createGufoJob(t, s, api.createPath)
			other := requestOther(t, s)
			assertBlocked(t, s, other)

			w := videoCall(s, "GET", path, "")
			assert.JSONEq(t, string(gufoFixture(t, "music_in_progress.json")), w.Body.String())
			require.Eventually(t, func() bool {
				job := inflightVideo(s).Job
				return job.State == "running" && *job.Progress > 0
			}, 5*time.Second, 50*time.Millisecond, "polling updates the row")

			upstream.set("completed")
			require.Eventually(t, func() bool { return inflightVideo(s).Job.State == "completed" }, 5*time.Second, 50*time.Millisecond)
			for _, extra := range api.extras {
				assert.Equal(t, "X:1", videoCall(s, "GET", path+extra, "").Body.String())
			}
			assertBlocked(t, s, other)

			assert.Equal(t, "RIFF", videoCall(s, "GET", path+"/content", "").Body.String())
			assertSwapped(t, s, other)
			assert.Equal(t, http.StatusNotFound, videoCall(s, "GET", path, "").Code)
		})
	}
}

func TestServer_GufoDeleteUnblocksSwap(t *testing.T) {
	for _, api := range gufoMediaJobs {
		t.Run(api.createPath, func(t *testing.T) {
			s, _ := newGufoServer(t)
			path := createGufoJob(t, s, api.createPath)
			other := requestOther(t, s)
			assertBlocked(t, s, other)

			w := videoCall(s, "DELETE", path, "")
			assert.JSONEq(t, string(gufoFixture(t, "music_deleted.json")), w.Body.String())
			assertSwapped(t, s, other)
		})
	}
}

func TestServer_GufoPreferWaitIsNotAJob(t *testing.T) {
	s, _ := newGufoServer(t)
	r := httptest.NewRequest("POST", "/v1/audio/music", strings.NewReader(`{"model":"video","prompt":"calm piano"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Prefer", "wait")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	assert.Equal(t, "RIFF", w.Body.String())
	assert.Nil(t, inflightVideo(s))
	assert.Equal(t, http.StatusNotFound, videoCall(s, "GET", w.Header().Get("Location"), "").Code)
	assertSwapped(t, s, requestOther(t, s))
}

func TestServer_GufoJobsBelongToTheirRoute(t *testing.T) {
	s, _ := newGufoServer(t)
	path := createGufoJob(t, s, "/v1/audio/music")
	id := strings.TrimPrefix(path, "/v1/audio/music/")
	for _, other := range []string{"/v1/audio/sound-effects/", "/v1/3d/generations/", "/v1/videos/"} {
		assert.Equal(t, http.StatusNotFound, videoCall(s, "GET", other+id, "").Code, other)
	}
	w := videoCall(s, "GET", "/v1/audio/music/nope", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "job nope not found")
}

func TestServer_GufoImageUpscaleIsRoutedByModel(t *testing.T) {
	s := newTestServer(newStubRouter([]string{"m"}, "ok"), newStubRouter(nil, ""))
	t.Cleanup(func() { s.tasks.Close(); s.store.Close() })
	w := videoCall(s, "POST", "/v1/images/upscale", `{"model":"m","image":"data:image/png;base64,AAAA"}`)
	assert.Equal(t, "ok", w.Body.String())

	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	require.NoError(t, mw.WriteField("model", "m"))
	require.NoError(t, mw.WriteField("scale", "2"))
	require.NoError(t, mw.Close())
	r := httptest.NewRequest("POST", "/v1/images/upscale", &form)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	assert.Equal(t, "ok", w.Body.String())

	assert.False(t, isGenerationCreate(r), "the image is in the answer, there is no job")
	assert.Equal(t, captureReqHeaders|captureRespHeaders, captureFieldsFor("/v1/images/upscale"))
}

func TestServer_GufoUpscaleAnswerIsNotKept(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		ex := exchange.Wrap(httptest.NewRecorder())
		obs := newResponseObserver(ex, "/v1/images/upscale", &hint.Request{}, false)
		obs.noUsage = true
		ex.Attach(obs)
		ex.Header().Set("Content-Type", "application/json")
		ex.WriteHeader(status)
		_, err := ex.Write([]byte(`{}`))
		require.NoError(t, err)
		assert.EqualValues(t, 2, obs.size)
		assert.Equal(t, status != http.StatusOK, obs.body.Len() > 0, "only an error is kept, for its message")
	}
}

func TestServer_GufoUpscaleIsRecorded(t *testing.T) {
	for name, test := range map[string]struct {
		path     string
		status   int
		body     string
		errorMsg string
	}{
		// Usage would be counted if the answer were read.
		"image":                  {"/v1/images/upscale", http.StatusOK, `{"data":[],"usage":{"prompt_tokens":3}}`, ""},
		"image through upstream": {"/upstream/m/v1/images/upscale", http.StatusOK, `{"data":[],"usage":{"prompt_tokens":3}}`, ""},
		"error":                  {"/v1/images/upscale", http.StatusBadRequest, `{"error":"bad scale"}`, "bad scale"},
	} {
		t.Run(name, func(t *testing.T) {
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 1)
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			handler := chain.New(CreateMetricsMiddleware(mm, cfg)).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				io.WriteString(w, test.body)
			})
			r := httptest.NewRequest("POST", test.path, strings.NewReader(`{"model":"m"}`))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			assert.Equal(t, test.body, w.Body.String())

			entries := metricsEntries(t, mm)
			require.Len(t, entries, 1)
			assert.Equal(t, test.status, entries[0].RespStatusCode)
			assert.Contains(t, entries[0].ErrorMsg, test.errorMsg)
			assert.Zero(t, entries[0].Tokens.InputTokens)
			assert.True(t, entries[0].HasCapture, "the headers are captured")
		})
	}
}
