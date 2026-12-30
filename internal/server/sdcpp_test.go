package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/server/async"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const sdcppJobPath = "/sdcpp/v1/jobs/job_19b4_00000001"

// sdcppVideo is larger than what is kept of a status response.
var sdcppVideo = strings.Repeat("GkXf", maxGenerationStatusBytes)

// sdcppUpstream answers like sd-server. As there, the keys of a job are sorted,
// which puts its status behind the video.
type sdcppUpstream struct {
	*httptest.Server
	status  atomic.Value
	created atomic.Value
	kind    atomic.Value
	// sent counts the times the video was sent, heads the HEAD requests.
	sent, heads, cancels atomic.Int32
}

func newSdcppUpstream(t *testing.T) *sdcppUpstream {
	t.Helper()
	u := &sdcppUpstream{}
	u.status.Store("queued")
	u.kind.Store("vid_gen")
	send := func(w http.ResponseWriter, r *http.Request, code int, v map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	job := func(w http.ResponseWriter, r *http.Request) {
		status := u.status.Load().(string)
		if status == "expired" {
			send(w, r, http.StatusGone, map[string]any{"error": "job expired"})
			return
		}
		v := map[string]any{"id": "job_19b4_00000001", "kind": u.kind.Load(), "status": status, "result": nil}
		switch status {
		case "generating":
			v["progress"] = map[string]any{"stage": "sampling", "completed": 7, "total": 28, "unit": "steps"}
			v["preview"] = map[string]any{"b64_json": sdcppVideo}
		case "completed":
			if u.kind.Load() == "img_gen" {
				v["result"] = map[string]any{"output_format": "png", "images": []any{map[string]any{"index": 0, "b64_json": "aW1hZ2U="}}}
			} else {
				v["result"] = map[string]any{"b64_json": sdcppVideo, "mime_type": "video/webm"}
			}
			if r.Method == http.MethodHead {
				u.heads.Add(1)
			} else {
				u.sent.Add(1)
			}
		}
		send(w, r, http.StatusOK, v)
	}
	mux := http.NewServeMux()
	create := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.created.Store(string(body))
		u.kind.Store(strings.TrimPrefix(r.URL.Path, "/sdcpp/v1/"))
		if gjson.GetBytes(body, "model").Exists() {
			send(w, r, http.StatusBadRequest, map[string]any{"code": "invalid_model_config"})
			return
		}
		send(w, r, http.StatusAccepted, map[string]any{
			"id": "job_19b4_00000001", "kind": u.kind.Load(), "status": "queued", "poll_url": sdcppJobPath,
		})
	}
	mux.HandleFunc("POST /sdcpp/v1/img_gen", create)
	mux.HandleFunc("POST /sdcpp/v1/vid_gen", create)
	mux.HandleFunc("GET /sdcpp/v1/jobs/{id}", job)
	mux.HandleFunc("POST /sdcpp/v1/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		u.cancels.Add(1)
		job(w, r)
	})
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// sd-server refuses a Host it does not know.
		if r.URL.Path != "/health" && r.Host != "example.com" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path != "/health" {
			mux.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(u.Close)
	return u
}

func newSdcppServer(t *testing.T, wait int) (*Server, *sdcppUpstream) {
	t.Helper()
	u := newSdcppUpstream(t)
	s := newVideoServerFor(t, wait, u.URL)
	w := videoCall(s, "POST", "/sdcpp/v1/vid_gen", `{"model":"video-alias","prompt":"a red ball","video_frames":22}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	assert.Equal(t, sdcppJobPath, gjson.Get(w.Body.String(), "poll_url").String())
	assert.JSONEq(t, `{"prompt":"a red ball","video_frames":22}`, u.created.Load().(string))
	return s, u
}

func waitForJobState(t *testing.T, s *Server, state string) {
	t.Helper()
	require.Eventually(t, func() bool {
		row := inflightVideo(s)
		return row != nil && row.Job.State == state
	}, 5*time.Second, 20*time.Millisecond)
}

func TestServer_SdcppBlocksSwapUntilResultIsRead(t *testing.T) {
	s, u := newSdcppServer(t, 60)
	other := requestOther(t, s)
	assertBlocked(t, s, other)

	u.status.Store("generating")
	waitForJobState(t, s, "running")
	row := inflightVideo(s)
	assert.Equal(t, "/sdcpp/v1/vid_gen", row.ReqPath)
	require.NotNil(t, row.Job.Progress)
	assert.Equal(t, 25, *row.Job.Progress)
	assert.Equal(t, http.StatusOK, videoCall(s, "GET", sdcppJobPath, "").Code)
	assertBlocked(t, s, other)

	u.status.Store("completed")
	waitForJobState(t, s, "completed")
	require.Eventually(t, func() bool { return u.heads.Load() > 0 }, 5*time.Second, 20*time.Millisecond)
	assert.EqualValues(t, 1, u.sent.Load(), "waiting for the client must not fetch the video again")
	assertBlocked(t, s, other)

	w := videoCall(s, "GET", sdcppJobPath, "")
	assert.Equal(t, sdcppVideo, gjson.Get(w.Body.String(), "result.b64_json").String())
	assertSwapped(t, s, other)
	assert.Equal(t, http.StatusNotFound, videoCall(s, "GET", sdcppJobPath, "").Code)
}

func TestServer_SdcppClientCancel(t *testing.T) {
	s, u := newSdcppServer(t, 60)
	u.status.Store("generating")
	other := requestOther(t, s)
	assert.Equal(t, http.StatusOK, videoCall(s, "POST", sdcppJobPath+"/cancel", "").Code)
	assertBlocked(t, s, other) // a running job stops some time after it was cancelled
	u.status.Store("cancelled")
	assertSwapped(t, s, other)
}

func TestServer_SdcppClientCancelThatCompletes(t *testing.T) {
	s, u := newSdcppServer(t, 0)
	u.status.Store("generating")
	other := requestOther(t, s)
	assert.Equal(t, http.StatusOK, videoCall(s, "POST", sdcppJobPath+"/cancel", "").Code)
	assertBlocked(t, s, other)
	u.status.Store("completed")
	assertSwapped(t, s, other)
}

func TestServer_SdcppInflightCancel(t *testing.T) {
	s, u := newSdcppServer(t, 60)
	other := requestOther(t, s)
	assertBlocked(t, s, other)
	assert.Equal(t, http.StatusOK, videoCall(s, "POST", "/api/inflight/"+inflightVideo(s).ID+"/cancel", "").Code)
	assert.EqualValues(t, 1, u.cancels.Load())
	assertBlocked(t, s, other)
	assert.NotNil(t, inflightVideo(s), "listed until sd-server stopped the job")
	u.status.Store("cancelled")
	assertSwapped(t, s, other)
	assert.Nil(t, inflightVideo(s))
}

func TestServer_SdcppExpiredResultEndsWait(t *testing.T) {
	s, u := newSdcppServer(t, 0)
	u.status.Store("completed")
	waitForJobState(t, s, "completed")
	u.status.Store("expired")
	assertSwapped(t, s, requestOther(t, s))
}

func TestServer_SdcppJobsAreSeparateFromVideos(t *testing.T) {
	s, _ := newSdcppServer(t, 60)
	w := videoCall(s, "GET", "/v1/videos/job_19b4_00000001", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "video job_19b4_00000001 not found")
	w = videoCall(s, "GET", "/sdcpp/v1/jobs/nope", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "job nope not found")
	w = videoCall(s, "POST", "/sdcpp/v1/jobs/nope/cancel", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "job nope not found")
}

func TestServer_SdcppStatus(t *testing.T) {
	for body, want := range map[string]async.Status{
		`{"status":"queued"}`: {State: async.Queued, Progress: -1},
		`{"status":"generating","progress":{"stage":"sampling","completed":14,"total":28}}`:         {State: async.Running, Progress: 50},
		`{"status":"generating","progress":{"stage":"conditioning","completed":null,"total":null}}`: {State: async.Running, Progress: -1},
		`{"status":"generating","progress":{"stage":"vae_decode","completed":1,"total":4}}`:         {State: async.Running, Progress: -1},
		`{"status":"completed"}`: {State: async.Completed, Progress: -1},
		`{"status":"failed"}`:    {State: async.Failed, Progress: -1},
		`{"status":"cancelled"}`: {State: async.Cancelled, Progress: -1},
	} {
		got, err := sdcppStatus([]byte(body))
		assert.NoError(t, err, body)
		assert.Equal(t, want, got, body)
	}
	_, err := sdcppStatus([]byte(`{"error":"job not found"}`))
	assert.Error(t, err)
}

func TestServer_JSONOutline(t *testing.T) {
	for _, long := range []string{
		strings.Repeat(`\"\\x`, 1000),
		strings.Repeat("x", maxOutlineString-1) + `\u0041\u0022tail`,
		strings.Repeat("x", maxOutlineString) + `\u0041tail`,
	} {
		testJSONOutline(t, long)
	}

	_, err := (&jsonOutline{}).Write(make([]byte, maxGenerationStatusBytes+1))
	assert.ErrorIs(t, err, io.ErrShortBuffer)
}

func testJSONOutline(t *testing.T, long string) {
	t.Helper()
	in := `{"a":"` + long + `","b":{"c":"\\"},"status":"completed"}`
	var o jsonOutline
	for _, c := range []byte(in) { // escapes split over writes
		_, err := o.Write([]byte{c})
		require.NoError(t, err)
	}
	require.True(t, json.Valid(o.buf.Bytes()), o.buf.String())
	assert.Less(t, o.buf.Len(), 1000)
	assert.Equal(t, `\`, gjson.GetBytes(o.buf.Bytes(), "b.c").String())
	assert.Equal(t, "completed", gjson.GetBytes(o.buf.Bytes(), "status").String())
}

func TestServer_SdcppImageJob(t *testing.T) {
	u := newSdcppUpstream(t)
	s := newVideoServerFor(t, 60, u.URL)
	w := videoCall(s, "POST", sdcppImagesPath, `{"model":"video-alias","prompt":"cat","batch_count":2}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	require.JSONEq(t, `{"prompt":"cat","batch_count":2}`, u.created.Load().(string))
	require.Equal(t, http.StatusOK, videoCall(s, "GET", sdcppJobPath, "").Code)
	require.Equal(t, http.StatusOK, videoCall(s, "POST", sdcppJobPath+"/cancel", "").Code)
	require.EqualValues(t, 1, u.cancels.Load())
}

func TestServer_SdcppImageBlocksSwapUntilResultIsRead(t *testing.T) {
	u := newSdcppUpstream(t)
	s := newVideoServerFor(t, 60, u.URL)
	w := videoCall(s, "POST", sdcppImagesPath, `{"model":"video-alias","prompt":"cat"}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	require.Equal(t, "img_gen", gjson.Get(w.Body.String(), "kind").String())
	other := requestOther(t, s)
	assertBlocked(t, s, other)
	u.status.Store("completed")
	waitForJobState(t, s, "completed")
	assertBlocked(t, s, other)
	w = videoCall(s, "GET", sdcppJobPath, "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "aW1hZ2U=", gjson.Get(w.Body.String(), "result.images.0.b64_json").String())
	assertSwapped(t, s, other)
}

func TestServer_SdcppImageActivity(t *testing.T) {
	u := newSdcppUpstream(t)
	s := newVideoServerFor(t, 0, u.URL)
	w := videoCall(s, "POST", sdcppImagesPath, `{"model":"video-alias","prompt":"cat"}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	require.Empty(t, metricsEntries(t, s.metrics), "accepting a job is not completion")
	require.Equal(t, http.StatusOK, videoCall(s, "GET", sdcppJobPath, "").Code)
	u.status.Store("completed")
	// The client can collect the result before the tracker's first poll.
	for range 2 {
		require.Equal(t, http.StatusOK, videoCall(s, "GET", sdcppJobPath, "").Code)
	}
	require.Eventually(t, func() bool { return inflightVideo(s) == nil }, 5*time.Second, 10*time.Millisecond)
	entries := metricsEntries(t, s.metrics)
	require.Len(t, entries, 1)
	entry := entries[0]
	assert.Equal(t, "image_generation", entry.Task)
	assert.Equal(t, "video", entry.Model)
	assert.Equal(t, sdcppImagesPath, entry.ReqPath)
	assert.Equal(t, "ip:192.0.2.1", entry.Src)
	assert.Equal(t, "local", entry.Route)
	assert.Equal(t, http.StatusOK, entry.RespStatusCode)
	assert.False(t, entry.HasCapture)
}

func TestServer_SdcppUnsuccessfulActivity(t *testing.T) {
	for state, code := range map[string]int{"failed": http.StatusInternalServerError, "cancelled": 499} {
		t.Run(state, func(t *testing.T) {
			s, u := newSdcppServer(t, 0)
			u.status.Store(state)
			require.Eventually(t, func() bool { return inflightVideo(s) == nil }, 5*time.Second, 10*time.Millisecond)
			entries := metricsEntries(t, s.metrics)
			require.Len(t, entries, 1)
			assert.Equal(t, code, entries[0].RespStatusCode)
			assert.Contains(t, entries[0].ErrorMsg, state)
		})
	}
}

func TestServer_SdcppVideoActivity(t *testing.T) {
	s, u := newSdcppServer(t, 0)
	u.status.Store("completed")
	waitForJobState(t, s, "completed")
	// No client has downloaded the result, and async.wait is unlimited.
	entries := metricsEntries(t, s.metrics)
	require.Len(t, entries, 1)
	assert.Equal(t, "video_generation", entries[0].Task)
	assert.Equal(t, "/sdcpp/v1/vid_gen", entries[0].ReqPath)
	assert.GreaterOrEqual(t, entries[0].DurationMs, 1000)
	assert.Equal(t, http.StatusOK, videoCall(s, "GET", sdcppJobPath, "").Code)
	require.Eventually(t, func() bool { return inflightVideo(s) == nil }, 5*time.Second, 10*time.Millisecond)
	assert.Len(t, metricsEntries(t, s.metrics), 1)
}
