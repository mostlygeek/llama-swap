package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// The native video API of stable-diffusion.cpp's sd-server, modelled on its
// documentation and source:
// https://github.com/leejet/stable-diffusion.cpp/blob/master/examples/server/api.md

const (
	sdcppGenerating = "generating"
	sdcppCancelled  = "cancelled"

	sdcppSteps  = 20
	sdcppFrames = 56
	sdcppFPS    = 24
	// sdcppSampling is the share of the video time spent sampling. Decoding
	// takes the rest.
	sdcppSampling = 0.9
)

var (
	sdcppFormats  = []string{"mp4"} // what videoContent is
	sdcppPreviews = []string{"none", "proj", "tae", "vae"}
)

// sdcppRequest is the part of a generation request that has an effect here.
type sdcppRequest struct {
	kind               string
	batchCount         int
	steps, frames, fps int
	preview            bool
}

// sdcppStore adds what sd-server knows about a job to a videoStore.
type sdcppStore struct {
	videos *videoStore

	mu       sync.Mutex
	requests map[string]sdcppRequest
}

func newSdcppStore(duration time.Duration, fail bool) *sdcppStore {
	return &sdcppStore{videos: newVideoStore(duration, fail), requests: map[string]sdcppRequest{}}
}

func (s *sdcppStore) register(mux *http.ServeMux, ready <-chan struct{}) {
	mux.HandleFunc("GET /sdcpp/v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, sdcppCapabilities())
	})
	create := func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !gjson.ValidBytes(body) || !gjson.ParseBytes(body).IsObject() {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
			return
		}
		kind := strings.TrimPrefix(r.URL.Path, "/sdcpp/v1/")
		req, code, err := parseSdcppRequest(body, kind)
		req.kind = kind
		if err != nil {
			resp := map[string]any{"error": err.Error()}
			if code != "" {
				resp["code"] = code
			}
			writeJSON(w, http.StatusBadRequest, resp)
			return
		}
		log.Printf("%s: %s", kind, shortenJSON(body))
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		v := s.videos.create(gjson.GetBytes(body, "prompt").String(), "", "")
		s.mu.Lock()
		s.requests[v.ID] = req
		s.mu.Unlock()
		writeJSON(w, http.StatusAccepted, map[string]any{
			"id": v.ID, "kind": kind, "status": v.Status,
			"created": v.CreatedAt * 1000, "poll_url": "/sdcpp/v1/jobs/" + v.ID,
		})
	}
	for _, path := range []string{"vid_gen", "img_gen"} {
		mux.HandleFunc("POST /sdcpp/v1/"+path, create)
	}
	mux.HandleFunc("GET /sdcpp/v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.writeJob(w, r.PathValue("id"))
	})
	mux.HandleFunc("POST /sdcpp/v1/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		s.videos.stop(r.PathValue("id"))
		s.writeJob(w, r.PathValue("id"))
	})
}

func parseSdcppRequest(body []byte, kind string) (req sdcppRequest, code string, err error) {
	// sd-server's "model" is an object that selects a recipe, so the name of a
	// model is an error.
	if gjson.GetBytes(body, "model").Exists() {
		return req, "invalid_model_config", fmt.Errorf("model selection must be an object with a recipe")
	}
	formats := sdcppFormats
	if kind == "img_gen" {
		formats = []string{"png"}
	}
	for path, valid := range map[string][]string{"output_format": formats, "preview": sdcppPreviews} {
		if v := gjson.GetBytes(body, path); v.Exists() && !slices.Contains(valid, v.String()) {
			return req, "", fmt.Errorf("invalid %s, must be one of [%s]", path, strings.Join(valid, ", "))
		}
	}
	req = sdcppRequest{steps: sdcppSteps, frames: sdcppFrames, fps: sdcppFPS, batchCount: 1}
	if count := gjson.GetBytes(body, "batch_count"); kind == "img_gen" && count.Exists() {
		if count.Type != gjson.Number || count.Float() != float64(count.Int()) || count.Int() < 1 || count.Int() > 8 {
			return req, "", fmt.Errorf("batch_count must be an integer from 1 to 8")
		}
		req.batchCount = int(count.Int())
	}
	for path, field := range map[string]*int{
		"sample_params.sample_steps": &req.steps, "video_frames": &req.frames, "fps": &req.fps,
	} {
		v := gjson.GetBytes(body, path)
		if !v.Exists() {
			continue
		}
		if v.Type != gjson.Number || v.Int() < 1 {
			return req, "", fmt.Errorf("invalid generation parameters")
		}
		*field = int(v.Int())
	}
	preview := gjson.GetBytes(body, "preview").String()
	req.preview = preview != "" && preview != "none"
	return req, "", nil
}

func (s *sdcppStore) writeJob(w http.ResponseWriter, id string) {
	v, ok := s.videos.get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "job not found"})
		return
	}
	s.mu.Lock()
	req := s.requests[id]
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, sdcppJob(v, req, s.videos.duration))
}

func sdcppJob(v video, req sdcppRequest, duration time.Duration) map[string]any {
	job := map[string]any{
		"id": v.ID, "kind": req.kind, "status": v.Status, "cancel_requested": v.ctx.Err() != nil,
		"created": v.CreatedAt * 1000, "started": nil, "completed": nil, "queue_position": 0,
		"result": nil, "error": nil,
		"progress": map[string]any{"stage": "queued", "detail": "", "pass": 0, "completed": nil, "total": nil, "unit": nil},
	}
	if !v.started.IsZero() {
		job["started"] = v.started.UnixMilli()
	}
	switch v.Status {
	case videoQueued:
		job["queue_position"] = 1
	case videoInProgress:
		job["status"] = sdcppGenerating
		done := float64(time.Since(v.started)) / (float64(duration) * sdcppSampling)
		if done >= 1 {
			job["progress"] = map[string]any{"stage": "vae_decode", "detail": "", "pass": 1, "completed": nil, "total": nil, "unit": nil}
			break
		}
		step := int(done * float64(req.steps))
		job["progress"] = map[string]any{"stage": "sampling", "detail": "", "pass": 1, "completed": step, "total": req.steps, "unit": "steps"}
		if req.preview && step > 0 {
			job["preview"] = map[string]any{"pass": 1, "step": step, "total_steps": req.steps, "b64_json": sdcppPreview(done)}
		}
	case videoCompleted:
		job["completed"] = *v.CompletedAt * 1000
		if req.kind == "img_gen" {
			images := make([]map[string]any, req.batchCount)
			data := sdcppPreview(1)
			for i := range images {
				images[i] = map[string]any{"index": i, "b64_json": data}
			}
			job["result"] = map[string]any{"output_format": "png", "images": images}
			break
		}
		job["result"] = map[string]any{
			"output_format": sdcppFormats[0], "mime_type": "video/mp4", "fps": req.fps, "frame_count": req.frames,
			"b64_json": base64.StdEncoding.EncodeToString(videoContent),
		}
	case sdcppCancelled:
		job["error"] = map[string]any{"code": "cancelled", "message": "job cancelled by client"}
	case videoFailed:
		job["error"] = v.Error
	}
	return job
}

// sdcppPreview draws a bar that fills up as the video is made.
func sdcppPreview(done float64) string {
	const width, height = 160, 90
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			c := color.RGBA{uint8(x), uint8(y * 2), 160, 255}
			if float64(x) > done*width {
				c = color.RGBA{40, 40, 48, 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func sdcppCapabilities() map[string]any {
	return map[string]any{
		"model":           map[string]any{"name": "fake-model.gguf", "stem": "fake-model", "path": "fake-model.gguf"},
		"current_mode":    "vid_gen",
		"supported_modes": []string{"vid_gen", "img_gen"},
		"samplers":        []string{"euler", "euler_a", "heun", "dpm++2m", "lcm"},
		"schedulers":      []string{"discrete", "karras", "simple"},
		"preview_modes":   sdcppPreviews,
		"loras": []map[string]any{
			{"name": "fake-turbo", "path": "fake-turbo.safetensors"},
			{"name": "fake-style", "path": "styles/fake-style.safetensors"},
		},
		"output_formats_by_mode": map[string]any{"vid_gen": sdcppFormats, "img_gen": []string{"png"}},
		"defaults_by_mode": map[string]any{"img_gen": map[string]any{"width": 512, "height": 512, "batch_count": 1, "output_format": "png"}, "vid_gen": map[string]any{
			"width": 864, "height": 480, "video_frames": sdcppFrames, "fps": sdcppFPS, "seed": -1,
			"strength": 0.75, "clip_skip": -1, "vace_strength": 1.0, "output_format": sdcppFormats[0], "output_compression": 100,
			"cache_mode": "disabled", "scm_policy_dynamic": true,
			"sample_params": map[string]any{
				"sample_steps": sdcppSteps, "sample_method": "euler", "scheduler": "discrete", "eta": nil, "flow_shift": nil,
				"guidance": map[string]any{"txt_cfg": 1.0, "img_cfg": nil, "distilled_guidance": 3.5},
			},
			"vae_tiling_params": map[string]any{
				"enabled": false, "temporal_tiling": false, "tile_size_w": 0, "tile_size_h": 0, "target_overlap": 0.5,
			},
		}},
		"features_by_mode": map[string]any{"vid_gen": map[string]any{
			"init_image": true, "end_image": true, "ref_images": true, "ref_videos": true, "ref_audios": true,
			"ref_video_audios": true, "control_frames": false, "high_noise_sample_params": false,
			"lora": true, "vae_tiling": true, "cache": true, "preview": true, "cancel_queued": true, "cancel_generating": true,
		}},
	}
}

// shortenJSON cuts long strings, such as images, so a request can be logged.
func shortenJSON(body []byte) string {
	const keep = 80
	var shorten func(v any) any
	shorten = func(v any) any {
		switch v := v.(type) {
		case string:
			if len(v) > keep {
				return fmt.Sprintf("%s... (%d bytes)", v[:keep/2], len(v))
			}
		case []any:
			for i := range v {
				v[i] = shorten(v[i])
			}
		case map[string]any:
			for key := range v {
				v[key] = shorten(v[key])
			}
		}
		return v
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return err.Error()
	}
	out, _ := json.Marshal(shorten(v))
	return string(out)
}
