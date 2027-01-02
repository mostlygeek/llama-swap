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
	rejectHead  atomic.Bool
	closedRange atomic.Bool
	status      atomic.Value
	created     atomic.Value
	kind        atomic.Value
	// sent counts the times the video was sent, heads the HEAD requests.
	sent, heads, cancels atomic.Int32
	cancelCode           atomic.Int32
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
		if r.Method == http.MethodHead && u.rejectHead.Load() {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if status == "completed" && r.Header.Get("Range") == "bytes=0-0" {
			// Ignore Range and stall with a large result still to send.
			w.Header().Set("Content-Length", "33554432")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				u.closedRange.Store(true)
			case <-time.After(3 * time.Second):
			}
			return
		}
		if status == "expired" {
			send(w, r, http.StatusGone, map[string]any{"error": "job expired"})
			return
		}
		v := map[string]any{"id": "job_19b4_00000001", "kind": u.kind.Load(), "status": status, "result": nil}
		switch status {
		case "generating":
			v["progress"] = map[string]any{"stage": "sampling", "completed": 7, "total": 28, "unit": "steps"}
			v["preview"] = map[string]any{"b64_json": sdcppVideo}
		case "failed":
			v["error"] = map[string]any{"code": "generation_failed", "message": "out of memory"}
		case "completed":
			if u.kind.Load() == "img_gen" {
				v["result"] = map[string]any{"output_format": "png", "images": []any{map[string]any{"index": 0, "b64_json": "aW1hZ2U="}}}
			} else {
				v["result"] = map[string]any{"b64_json": sdcppVideo, "mime_type": "video/webm", "frame_count": 25, "fps": 24}
			}
			v["created"], v["started"], v["completed"] = 1798756624359, 1798756624399, 1798756657697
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
		if code := u.cancelCode.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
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

func TestServer_SdcppAcceptedCancel(t *testing.T) {
	s, u := newSdcppServer(t, 0)
	u.status.Store("generating")
	u.cancelCode.Store(http.StatusAccepted)
	other := requestOther(t, s)
	require.Equal(t, http.StatusAccepted, videoCall(s, "POST", sdcppJobPath+"/cancel", "").Code)
	assertBlocked(t, s, other)
	// The job finished before the cancellation took effect. The caller
	// has already given up the result, so no download is coming.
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

func TestServer_SdcppExpiredResultWithoutHead(t *testing.T) {
	s, u := newSdcppServer(t, 0)
	u.rejectHead.Store(true)
	u.status.Store("completed")
	waitForJobState(t, s, "completed")
	require.Eventually(t, u.closedRange.Load, 4*time.Second, 20*time.Millisecond)
	require.NotNil(t, inflightVideo(s))
	u.status.Store("expired")
	require.Eventually(t, func() bool { return inflightVideo(s) == nil }, 5*time.Second, 20*time.Millisecond)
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
		`{"status":"cancelled"}`: {State: async.Failed, Progress: -1},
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
		strings.Repeat(`\"\\x`, maxOutlineString),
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
	assert.Less(t, o.buf.Len(), 2*maxOutlineString+100)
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

func TestServer_SdcppIncompleteResultKeepsModel(t *testing.T) {
	var retry atomic.Bool
	const result = `{"result":{"b64_json":"dmlkZW8="},"status":"completed"}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
		case "/sdcpp/v1/vid_gen":
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"id":"1","status":"queued"}`))
		case "/sdcpp/v1/jobs/1":
			// HTTP completes normally, but the first JSON document is incomplete.
			if retry.Load() {
				w.Write([]byte(result))
			} else {
				w.Write([]byte(result[:len(result)-1]))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	s := newVideoServerFor(t, 0, upstream.URL)
	w := videoCall(s, "POST", "/sdcpp/v1/vid_gen", `{"model":"video","prompt":"cat"}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	other := requestOther(t, s)
	first := videoCall(s, "GET", "/sdcpp/v1/jobs/1", "")
	require.Equal(t, http.StatusOK, first.Code)
	require.False(t, gjson.ValidBytes(first.Body.Bytes()))
	assertBlocked(t, s, other)
	retry.Store(true)
	second := videoCall(s, "GET", "/sdcpp/v1/jobs/1", "")
	require.Equal(t, result, second.Body.String())
	assertSwapped(t, s, other)
}

func TestServer_GenerationStatusRequiresCompleteJSON(t *testing.T) {
	for _, api := range generationAPIs {
		for _, body := range []string{`{"status":"failed"`, `{"status":"completed","result":`, `{"status":"completed"}unexpected`} {
			_, err := api.readStatus([]byte(body))
			require.Error(t, err, api.jobsPath, body)
		}
	}
}

func TestServer_JSONOutlineAcrossMediaChunks(t *testing.T) {
	var outline jsonOutline
	for _, chunk := range []string{
		`{"media":"` + strings.Repeat("a", maxOutlineString),
		strings.Repeat("b", 32<<10),
		`\`, `u0041`, `\"`, `tail","status":"completed"}`,
	} {
		n, err := outline.Write([]byte(chunk))
		require.NoError(t, err)
		require.Equal(t, len(chunk), n)
	}
	assert.Equal(t, `{"media":"`+strings.Repeat("a", maxOutlineString)+`","status":"completed"}`, outline.buf.String())
}

func BenchmarkJSONOutlineMedia(b *testing.B) {
	chunk := []byte(sdcppVideo[:32<<10])
	b.SetBytes(int64(len(sdcppVideo)))
	b.ReportAllocs()
	for b.Loop() {
		var o jsonOutline
		o.Write([]byte(`{"media":"`))
		for range len(sdcppVideo) / len(chunk) {
			o.Write(chunk)
		}
		o.Write([]byte(`","status":"completed"}`))
	}
}
