package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// The /v1/videos API, modelled on responses captured from a real server
// (testdata/videos). Jobs run one at a time in the order they were created and
// live only in memory, so stopping fake-model loses them.

// videoContent is a real, very short clip, so clients can play the result.
//
//go:embed testdata/videos/video.mp4
var videoContent []byte

const (
	videoSteps    = 50
	videoLifetime = time.Hour

	videoQueued     = "queued"
	videoInProgress = "in_progress"
	videoCompleted  = "completed"
	videoFailed     = "failed"
)

type videoError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type video struct {
	ID          string      `json:"id"`
	Object      string      `json:"object"`
	Model       string      `json:"model"`
	Status      string      `json:"status"`
	Progress    int         `json:"progress"`
	StepsDone   *int        `json:"steps_done,omitempty"`
	StepsTotal  *int        `json:"steps_total,omitempty"`
	CreatedAt   int64       `json:"created_at"`
	CompletedAt *int64      `json:"completed_at"`
	ExpiresAt   *int64      `json:"expires_at"`
	Prompt      string      `json:"prompt"`
	Seconds     string      `json:"seconds"`
	Size        string      `json:"size"`
	RemixedFrom *string     `json:"remixed_from_video_id"`
	Error       *videoError `json:"error"`

	started time.Time
	cancel  context.CancelFunc
	ctx     context.Context
}

// videoStore holds the jobs and runs them.
type videoStore struct {
	duration time.Duration
	fail     bool

	mu     sync.Mutex
	videos []*video
	// turn is held by the job being generated.
	turn chan struct{}
}

func newVideoStore(duration time.Duration, fail bool) *videoStore {
	return &videoStore{duration: duration, fail: fail, turn: make(chan struct{}, 1)}
}

func (s *videoStore) create(prompt, seconds, size string) video {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	ctx, cancel := context.WithCancel(context.Background())
	v := &video{
		ID:        "video_" + hex.EncodeToString(id),
		Object:    "video",
		Model:     "fake-model",
		Status:    videoQueued,
		CreatedAt: time.Now().Unix(),
		Prompt:    prompt,
		Seconds:   seconds,
		Size:      size,
		ctx:       ctx,
		cancel:    cancel,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.videos = append(s.videos, v)
	go s.run(v)
	return *v
}

func (s *videoStore) run(v *video) {
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-v.ctx.Done():
		s.setCancelled(v)
		return
	}

	s.mu.Lock()
	v.Status = videoInProgress
	v.started = time.Now()
	s.mu.Unlock()

	if !sleepFor(v.ctx, s.duration) {
		s.setCancelled(v)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateProgress(v)
	if s.fail {
		v.Status = videoFailed
		v.Error = &videoError{Code: "generation_failed", Message: "failed because of -video-fail"}
		return
	}
	now := time.Now()
	completed, expires := now.Unix(), now.Add(videoLifetime).Unix()
	v.Status = videoCompleted
	v.CompletedAt, v.ExpiresAt = &completed, &expires
	v.Progress = 100
}

func (s *videoStore) setCancelled(v *video) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v.Status = sdcppCancelled
}

// stop cancels a job but keeps it, unlike delete. Its status changes some time
// after stop returned.
func (s *videoStore) stop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.videos {
		if v.ID == id && (v.Status == videoQueued || v.Status == videoInProgress) {
			v.cancel()
		}
	}
}

// updateProgress must be called with mu held.
func (s *videoStore) updateProgress(v *video) {
	if v.Status != videoInProgress {
		return
	}
	done, total := videoSteps, videoSteps
	if elapsed := time.Since(v.started); elapsed < s.duration {
		done = int(videoSteps * elapsed / s.duration)
	}
	v.StepsDone, v.StepsTotal = &done, &total
	// A real server stays short of 100 until the video is encoded.
	v.Progress = min(done*100/total, 99)
}

func (s *videoStore) get(id string) (video, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.videos {
		if v.ID == id {
			s.updateProgress(v)
			return *v, true
		}
	}
	return video{}, false
}

func (s *videoStore) list() []video {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]video, 0, len(s.videos))
	for _, v := range slices.Backward(s.videos) {
		s.updateProgress(v)
		out = append(out, *v)
	}
	return out
}

func (s *videoStore) delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, v := range s.videos {
		if v.ID == id {
			v.cancel()
			s.videos = slices.Delete(s.videos, i, i+1)
			return true
		}
	}
	return false
}

func (s *videoStore) register(mux *http.ServeMux, ready <-chan struct{}) {
	mux.HandleFunc("POST /v1/videos", func(w http.ResponseWriter, r *http.Request) {
		prompt, seconds, size, err := readVideoRequest(r)
		if err != nil {
			writeVideoError(w, http.StatusBadRequest, "", err.Error())
			return
		}
		if prompt == "" {
			writeVideoError(w, http.StatusBadRequest, "prompt", "prompt: the prompt is required, as a non-empty string")
			return
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		writeJSON(w, http.StatusOK, s.create(prompt, seconds, size))
	})
	mux.HandleFunc("GET /v1/videos", func(w http.ResponseWriter, r *http.Request) {
		videos := s.list()
		resp := map[string]any{"object": "list", "data": videos, "first_id": nil, "last_id": nil, "has_more": false}
		if len(videos) > 0 {
			resp["first_id"], resp["last_id"] = videos[0].ID, videos[len(videos)-1].ID
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("GET /v1/videos/{id}", func(w http.ResponseWriter, r *http.Request) {
		if v, ok := s.get(r.PathValue("id")); ok {
			writeJSON(w, http.StatusOK, v)
			return
		}
		writeVideoNotFound(w, r)
	})
	mux.HandleFunc("GET /v1/videos/{id}/content", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.get(r.PathValue("id"))
		switch {
		case !ok:
			writeVideoNotFound(w, r)
		case v.Status != videoCompleted:
			writeVideoError(w, http.StatusBadRequest, "id", fmt.Sprintf("id: video '%s' is %s", v.ID, v.Status))
		default:
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", fmt.Sprint(len(videoContent)))
			_, _ = w.Write(videoContent)
		}
	})
	mux.HandleFunc("DELETE /v1/videos/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !s.delete(id) {
			writeVideoNotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "object": "video.deleted", "deleted": true})
	})
}

// readVideoRequest accepts JSON and form bodies, as OpenAI clients send both.
func readVideoRequest(r *http.Request) (prompt, seconds, size string, err error) {
	seconds, size = "4", "720x1280"
	var field func(string) string
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			return "", "", "", err
		}
		field = r.FormValue
	} else {
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return "", "", "", fmt.Errorf("request body is not valid JSON: %w", err)
		}
		field = func(name string) string { return gjson.GetBytes(body, name).String() }
	}
	if v := field("seconds"); v != "" {
		seconds = v
	}
	if v := field("size"); v != "" {
		size = v
	}
	return field("prompt"), seconds, size, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeVideoNotFound(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, videoErrorBody("not_found_error", "", "no model holds /v1/videos/"+r.PathValue("id")))
}

func writeVideoError(w http.ResponseWriter, status int, param, message string) {
	writeJSON(w, status, videoErrorBody("invalid_request_error", param, message))
}

func videoErrorBody(kind, param, message string) map[string]any {
	e := map[string]any{"message": message, "type": kind, "param": nil, "code": nil}
	if param != "" {
		e["param"] = param
	}
	return map[string]any{"error": e}
}
