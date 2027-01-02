package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/server/async"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Image and video generation run in the background. Only the create request
// names a model. Tracking the job keeps the model loaded and routes later
// requests by job ID.

// generationAPI describes how a model server creates and tracks jobs.
type generationAPI struct {
	// createPath makes a job. jobsPath + "/" + ID reads its status.
	createPath string
	jobsPath   string
	// cancelMethod and cancelSuffix cancel a job, the suffix being added to
	// the path of its status.
	cancelMethod string
	cancelSuffix string
	// slowCancel is set when a cancelled job is only asked to stop. Its status
	// tells when it did.
	slowCancel bool
	status     func(body []byte) (async.Status, error)
	// inlineResult is set when the status of a completed job contains the
	// generated media, so reading the status is also the download.
	inlineResult bool
	// ownModelParam is set when the server has its own meaning for "model" in
	// the body, so the name that picked the model here must not reach it.
	ownModelParam bool
}

// readStatus requires a complete document. A field lookup can return a
// terminal status from a partial response and release the model too early.
func (api *generationAPI) readStatus(body []byte) (async.Status, error) {
	if !gjson.ValidBytes(body) {
		return async.Status{Progress: -1}, fmt.Errorf("invalid generation job JSON")
	}
	return api.status(body)
}

const videosPath = "/v1/videos"

// openAIVideos is the OpenAI style API.
var openAIVideos = &generationAPI{
	createPath:   videosPath,
	jobsPath:     videosPath,
	cancelMethod: http.MethodDelete,
	status:       videoStatus,
}

var generationAPIs = []*generationAPI{openAIVideos, sdcppJobs}

func isGenerationCreate(r *http.Request) bool {
	return r.Method == http.MethodPost && isGenerationCreatePath(r.URL.Path)
}

func isGenerationCreatePath(path string) bool {
	return path == sdcppImagesPath || slices.ContainsFunc(generationAPIs, func(api *generationAPI) bool {
		return path == api.createPath
	})
}

// maxGenerationStatusBytes bounds a status, which is small JSON once the contents
// of long strings are left out.
const maxGenerationStatusBytes = 1 << 20

const finalStatusTimeout = 3 * time.Second

// generationJob is the async.Backend for a generationAPI.
type generationJob struct {
	api   *generationAPI
	id    string
	model string
	wait  time.Duration
	lease *router.Lease
	// auth has the credentials the job was created with. A model server that
	// checks them wants them for polling and cancelling too.
	auth http.Header
	// host is the Host the job was created with, which the model server is
	// known to accept.
	host string
	// tailcat is set when a Tailcat client created the job, for which the model
	// had to be one that Tailcat exposes.
	tailcat bool
	// row is the job's activity row. It is nil when activity is not recorded.
	row *jobRow
	// completed is only used by Poll, which is never called concurrently.
	completed bool
}

func (j *generationJob) ID() string          { return j.id }
func (j *generationJob) Model() string       { return j.model }
func (j *generationJob) Wait() time.Duration { return j.wait }

// send makes a request about the job. gone means there is no job to ask about.
func (j *generationJob) send(ctx context.Context, method, suffix string) (body []byte, gone bool, err error) {
	r, err := http.NewRequestWithContext(ctx, method, j.api.jobsPath+"/"+url.PathEscape(j.id)+suffix, nil)
	if err != nil {
		return nil, false, err
	}
	r.Host = j.host
	maps.Copy(r.Header, j.auth)
	w := &pollRecorder{header: make(http.Header)}
	if method == http.MethodGet {
		r = r.WithContext(process.WithBodyAbort(ctx, w))
	}
	if !j.lease.Serve(w, r) {
		return nil, true, nil
	}

	// Some servers only implement GET for a job. A finished result may
	// have no collection timeout, so we must still notice its removal.
	if method == http.MethodHead && (w.status == http.StatusMethodNotAllowed || w.status == http.StatusNotImplemented) {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		// Ask for one byte and stop at the headers even if the server
		// ignores Range. The response may contain the entire video.
		r = r.Clone(process.WithHeadersOnly(ctx))
		r.Method = http.MethodGet
		r.Header.Set("Range", "bytes=0-0")
		w = &pollRecorder{header: make(http.Header)}
		if !j.lease.Serve(w, r) {
			return nil, true, nil
		}
	}

	switch {
	case w.status == http.StatusNotFound || w.status == http.StatusGone:
		return nil, true, nil
	case w.status < 200 || w.status > 299:
		return nil, false, fmt.Errorf("%s answered %d", r.Method, w.status)
	}
	// Background polls run outside an HTTP server, so ReverseProxy can
	// return normally after a short read. Check the bytes before outlining:
	// even a complete JSON object can be a prefix of a cut-off response.
	if method == http.MethodGet {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if w.err != nil {
			return nil, false, w.err
		}
		if length := w.header.Get("Content-Length"); length != "" {
			if n, err := strconv.ParseInt(length, 10, 64); err != nil || n != w.written {
				return nil, false, io.ErrUnexpectedEOF
			}
		}
	}
	return w.body.buf.Bytes(), false, nil
}

func (j *generationJob) Poll(ctx context.Context) (async.Status, error) {
	// Once completed, all there is to learn is whether the server still has the
	// job. HEAD does that without sending the whole result with every poll.
	if j.completed && j.api.inlineResult {
		_, gone, err := j.send(ctx, http.MethodHead, "")
		if gone || err != nil {
			return async.Status{State: async.Gone}, err
		}
		return async.Status{State: async.Completed, Progress: -1}, nil
	}

	body, gone, err := j.send(ctx, http.MethodGet, "")
	if gone || err != nil {
		return async.Status{State: async.Gone}, err
	}
	status, err := j.api.readStatus(body)
	j.completed = err == nil && status.State == async.Completed
	if err == nil {
		j.row.observe(status, body)
	}
	return status, err
}

// readFinalStatus gets the results of a job that was downloaded before a status
// said that it completed.
func (j *generationJob) readFinalStatus() {
	if j.row.ended() {
		return
	}
	// The client may already be gone.
	ctx, cancel := context.WithTimeout(context.Background(), finalStatusTimeout)
	defer cancel()
	body, gone, err := j.send(ctx, http.MethodGet, "")
	if gone || err != nil {
		return
	}
	if status, err := j.api.readStatus(body); err == nil {
		j.row.observe(status, body)
	}
}

func (j *generationJob) Cancel(ctx context.Context) (stopped bool, err error) {
	j.row.setCancelled(true)
	_, gone, err := j.send(ctx, j.api.cancelMethod, j.api.cancelSuffix)
	if err != nil {
		j.row.setCancelled(false)
	}
	return gone || !j.api.slowCancel, err
}

func videoStatus(body []byte) (async.Status, error) {
	status := async.Status{Progress: -1}
	if p := gjson.GetBytes(body, "progress"); p.Type == gjson.Number {
		status.Progress = min(max(int(p.Int()), 0), 100)
	}
	switch name := gjson.GetBytes(body, "status").String(); name {
	case "queued":
		status.State = async.Queued
	case "in_progress":
		status.State = async.Running
	case "completed":
		status.State = async.Completed
	case "failed", "cancelled", "canceled", "expired":
		status.State = async.Failed
	default:
		return status, fmt.Errorf("unknown video status %q", name)
	}
	return status, nil
}

// handleGenerationCreate forwards a request that creates a job and tracks the job.
func (s *Server) handleGenerationCreate(api *generationAPI, w http.ResponseWriter, r *http.Request) {
	data, err := swaputil.FetchContext(r, s.cfg)
	if err != nil {
		swaputil.SendError(w, r, swaputil.ErrNoModelInContext)
		return
	}
	// The same answer for a peer's model and an unknown one, so it tells a
	// client nothing about models it was not granted.
	if !s.local.Handles(data.ModelID) {
		swaputil.SendResponse(w, r, http.StatusNotFound,
			fmt.Sprintf("no local model %s: %s does not support peer models", data.ModelID, r.URL.Path))
		return
	}

	if api.ownModelParam {
		if err := dropModelParam(r); err != nil {
			swaputil.SendResponse(w, r, http.StatusBadRequest, "could not read request body")
			return
		}
	}

	// The job ID is read from the response. Without this header the proxy's
	// transport negotiates compression itself and hands over plain JSON.
	r.Header.Del("Accept-Encoding")

	// The lease keeps the model from being swapped out between this request
	// ending and its job being tracked, and then until the job is done.
	r, lease := router.WithLease(r)
	tracked := false
	defer func() {
		if !tracked {
			lease.Release()
		}
	}()

	original := w.Header().Clone()
	capture := &jobCapture{ResponseWriter: w}
	s.route(capture, r, data.ModelID)

	// Track before answering, so the client's first status request finds it.
	if capture.capturing {
		// A prefix can contain a usable ID even when the response was cut
		// short. Tracking it would hold the model for a job the client
		// could not read. No final response has been committed yet.
		if capture.aborted || (capture.body.Len() > 0 && !gjson.ValidBytes(capture.body.Bytes())) {
			clear(w.Header())
			maps.Copy(w.Header(), original)
			swaputil.SendResponse(w, r, http.StatusBadGateway, "incomplete or invalid job creation response")
			return
		}
		id := gjson.GetBytes(capture.body.Bytes(), "id").String()
		if id != "" && lease.Active() {
			tracked = true
			// Polling reports a status that cannot be read here.
			status, err := api.readStatus(capture.body.Bytes())
			row := jobRowFrom(r.Context())
			row.jobCreated()
			if err == nil {
				row.observe(status, capture.body.Bytes())
			}
			s.trackTask(r, &generationJob{
				api:   api,
				id:    id,
				model: data.ModelID,
				wait:  time.Duration(s.cfg.Models[data.ModelID].Async.Wait) * time.Second,
				lease: lease,
				auth:  authHeaders(r.Header),
				host:  r.Host,

				tailcat: isTailcatRequest(r.Context()),
				row:     row,
			}, status, lease, row.close)
		} else {
			s.logs.ProxyLogs.Warnf("model %s: no job to follow in the response to %s", data.ModelID, r.URL.Path)
		}
	}
	capture.send()
}

// dropModelParam removes "model" from a JSON body.
func dropModelParam(r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	body, err = sjson.DeleteBytes(body, "model")
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.Header.Del("Transfer-Encoding")
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r.ContentLength = int64(len(body))
	return nil
}

// authHeaders copies the headers a client's credentials can be in.
func authHeaders(h http.Header) http.Header {
	auth := make(http.Header)
	for _, name := range []string{"Authorization", "X-Api-Key"} {
		if values := h.Values(name); len(values) > 0 {
			auth[name] = slices.Clone(values)
		}
	}
	return auth
}

// trackTask follows a job created by r. Until it is done it keeps the lease
// and is listed with the in-flight requests. ended is called when it is.
func (s *Server) trackTask(r *http.Request, backend async.Backend, status async.Status, lease *router.Lease, ended func()) {
	// Cancelling the row looks up the task, so the task must be there first.
	var row string
	listed := make(chan struct{})
	task := s.tasks.Track(backend, status, func(status async.Status) {
		<-listed
		s.inflight.SetJob(row, inflightJob(backend.ID(), status))
	}, ended)
	row = s.inflight.AddJob(r, inflightJob(backend.ID(), status))
	close(listed)
	go func() {
		<-task.Done()
		s.inflight.Remove(row)
		lease.Release()
	}()
}

func inflightJob(id string, status async.Status) swaputil.InflightJob {
	job := swaputil.InflightJob{ID: id, State: status.State.String()}
	if status.Progress >= 0 {
		job.Progress = &status.Progress
	}
	return job
}

// handleGenerationJob forwards a request about one job to the model running it. It
// never starts a model: the job was lost when its model stopped.
func (s *Server) handleGenerationJob(api *generationAPI, w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, ok := s.lookupGenerationJob(api, id)
	if ok && isTailcatRequest(r.Context()) && !job.tailcat && !tailcatModelAllowed(s.cfg.Tailcat.Models, job.model) {
		ok = false
	}
	if !ok {
		api.sendNotFound(w, r, id)
		return
	}
	s.routeVia(w, r, job.model, func(w http.ResponseWriter, r *http.Request) {
		status := &statusWriter{ResponseWriter: w}
		// The client can learn that the job ended before the next poll does,
		// and with an inline result that is also the download.
		readsStatus := r.Method == http.MethodGet && r.URL.Path == api.jobsPath+"/"+id
		if api.inlineResult || readsStatus {
			status.outline = &jsonOutline{}
			// As in handleGenerationCreate, to be able to read the response.
			r.Header.Del("Accept-Encoding")
		}
		cancels := r.Method == api.cancelMethod
		if cancels {
			job.row.setCancelled(true)
		}
		served := job.lease.Serve(status, r)
		if cancels && status.code >= 400 && status.code != http.StatusNotFound && status.code != http.StatusGone {
			job.row.setCancelled(false)
		}
		if !served {
			if !job.lease.Active() {
				s.tasks.Remove(id)
			}
			api.sendNotFound(w, r, id)
			return
		}
		if api.slowCancel && cancels && status.code >= 200 && status.code < 300 {
			// Even if the client did not stay for the answer.
			s.tasks.Cancelled(id)
			return
		}
		if status.err != nil || r.Context().Err() != nil {
			return
		}
		if readsStatus && status.code == http.StatusOK {
			st, err := api.readStatus(status.outline.buf.Bytes())
			if err != nil {
				return
			}
			job.row.observe(st, status.outline.buf.Bytes())
			if api.inlineResult && st.State == async.Completed {
				s.tasks.Collected(id)
			}
			return
		}
		switch {
		case r.Method == http.MethodDelete && status.code >= 200 && status.code <= 299:
			s.tasks.Remove(id)
		case isVideoDownload(r) && status.fullDownload():
			job.readFinalStatus()
			job.row.downloaded()
			s.tasks.Collected(id)
		}
	})
}

func (s *Server) lookupGenerationJob(api *generationAPI, id string) (*generationJob, bool) {
	task, ok := s.tasks.Lookup(id)
	if !ok {
		return nil, false
	}
	job, ok := task.Backend().(*generationJob)
	return job, ok && job.api == api
}

// isVideoDownload reports whether r fetches the video itself. OpenAI serves
// thumbnails and spritesheets from the same path, and a client may read those
// before the video.
func isVideoDownload(r *http.Request) bool {
	if r.Method != http.MethodGet || r.Pattern != "GET "+videosPath+"/{id}/content" {
		return false
	}
	variant := r.URL.Query().Get("variant")
	return variant == "" || variant == "video"
}

func (api *generationAPI) sendNotFound(w http.ResponseWriter, r *http.Request, id string) {
	kind := "video"
	if api == sdcppJobs {
		kind = "job"
	}
	swaputil.SendResponse(w, r, http.StatusNotFound, fmt.Sprintf("%s %s not found", kind, id))
}

// jobCapture holds back a successful JSON response so the job in it can be
// tracked before the client sees it. Everything else passes through.
type jobCapture struct {
	http.ResponseWriter
	wroteHeader bool
	capturing   bool
	aborted     bool
	status      int
	body        bytes.Buffer
}

func (c *jobCapture) WriteHeader(status int) {
	if swaputil.IsInformationalStatus(status) {
		c.ResponseWriter.WriteHeader(status)
		return
	}
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true
	mediaType, _, _ := mime.ParseMediaType(c.Header().Get("Content-Type"))
	if status >= 200 && status <= 299 && mediaType == "application/json" {
		c.capturing = true
		c.status = status
		return
	}
	c.ResponseWriter.WriteHeader(status)
}

func (c *jobCapture) Write(b []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	if c.capturing {
		return c.body.Write(b)
	}
	return c.ResponseWriter.Write(b)
}

func (c *jobCapture) Flush() {
	if c.capturing {
		return
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *jobCapture) MarkAborted() {
	if c.capturing {
		c.aborted = true
	} else {
		swaputil.MarkAborted(c.ResponseWriter)
	}
}

// MarkStatus and WroteHeader implement swaputil.StatusMarker.
func (c *jobCapture) MarkStatus(code int) {
	if m, ok := c.ResponseWriter.(swaputil.StatusMarker); ok {
		m.MarkStatus(code)
	}
}

func (c *jobCapture) WroteHeader() bool { return c.wroteHeader }

// send delivers a captured response to the client.
func (c *jobCapture) send() {
	if c.capturing {
		c.ResponseWriter.WriteHeader(c.status)
		_, _ = c.ResponseWriter.Write(c.body.Bytes())
	}
}

// statusWriter notes how a response went while passing it through.
type statusWriter struct {
	http.ResponseWriter
	written int64
	code    int
	err     error
	// outline, if set, gets a copy of the body.
	outline *jsonOutline
}

// A range request such as bytes=0- can return the entire video in one
// 206 response. Never combine ranges across requests or clients.
func (w *statusWriter) fullDownload() bool {
	if w.code != http.StatusPartialContent {
		return w.code == http.StatusOK && w.written > 0
	}
	spans := w.Header().Values("Content-Range")
	if w.written == 0 || len(spans) != 1 {
		return false
	}
	media, _, _ := mime.ParseMediaType(w.Header().Get("Content-Type"))
	return media != "multipart/byteranges" && spans[0] == fmt.Sprintf("bytes 0-%d/%d", w.written-1, w.written)
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 && !swaputil.IsInformationalStatus(code) {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.written += int64(n)
	if err != nil {
		w.err = err
	}
	if w.outline != nil {
		_, _ = w.outline.Write(b)
	}
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// MarkAborted implements swaputil.AbortMarker.
func (w *statusWriter) MarkAborted() { w.err = http.ErrAbortHandler }

// MarkStatus and WroteHeader implement swaputil.StatusMarker.
func (w *statusWriter) MarkStatus(code int) {
	if m, ok := w.ResponseWriter.(swaputil.StatusMarker); ok {
		m.MarkStatus(code)
	}
}

func (w *statusWriter) WroteHeader() bool { return w.code != 0 }

// pollRecorder keeps the response to a request llama-swap makes itself.
type pollRecorder struct {
	written int64
	err     error
	header  http.Header
	status  int
	body    jsonOutline
}

func (r *pollRecorder) MarkAborted() {
	if r.err == nil {
		r.err = io.ErrUnexpectedEOF
	}
}

func (r *pollRecorder) Header() http.Header { return r.header }

func (r *pollRecorder) WriteHeader(status int) {
	if r.status == 0 && !swaputil.IsInformationalStatus(status) {
		r.status = status
	}
}

func (r *pollRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.body.Write(b)
	r.written += int64(n)
	if err != nil {
		r.err = err
	}
	return n, err
}

// maxOutlineString is how much of each string a jsonOutline keeps.
//
// stable-diffusion.cpp only reports the size of a video in a text that starts
// with the prompts, so this has to be longer than most prompts.
const maxOutlineString = 4096

// jsonOutline keeps the JSON written to it with long strings cut short, so that
// a status can be read from a response that also has generated media or a preview
// in it. The rest is limited to maxGenerationStatusBytes.
type jsonOutline struct {
	buf      bytes.Buffer
	inString bool
	length   int
	escape   escapeState
}

// escapeState is where in an escape sequence a string is. A value from 1 to 4
// is the number of digits of a \u escape still to come.
type escapeState int

const (
	noEscape     escapeState = 0
	unicodeStart escapeState = 4
	afterSlash   escapeState = 5
)

func (s escapeState) next(c byte) escapeState {
	switch {
	case s == noEscape && c == '\\':
		return afterSlash
	case s == afterSlash && c == 'u':
		return unicodeStart
	case s == noEscape || s == afterSlash:
		return noEscape
	}
	return s - 1
}

func (o *jsonOutline) Write(p []byte) (int, error) {
	// Most chunks of a base64 result are entirely inside a string whose
	// prefix we already kept. Only a quote or escape can change the parser
	// state until that string ends.
	if o.inString && o.length >= maxOutlineString && o.escape == noEscape &&
		bytes.IndexByte(p, '"') < 0 && bytes.IndexByte(p, '\\') < 0 {
		return len(p), nil
	}
	for i, c := range p {
		keep := true
		switch {
		case !o.inString:
			o.inString = c == '"'
			o.length = 0
		case c == '"' && o.escape == noEscape:
			o.inString = false
		default:
			// An escape is kept or dropped as a whole.
			if o.escape == noEscape {
				o.length++
			}
			keep = o.length <= maxOutlineString
			o.escape = o.escape.next(c)
		}
		if !keep {
			continue
		}
		if o.buf.Len() >= maxGenerationStatusBytes {
			return i, io.ErrShortBuffer
		}
		o.buf.WriteByte(c)
	}
	return len(p), nil
}
