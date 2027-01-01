package server

import (
	"cmp"
	"context"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/server/async"
	"github.com/mostlygeek/llama-swap/internal/server/usage"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/tidwall/gjson"
)

// jobRow keeps the activity row of a background job up to date.
//
// The metrics middleware makes one for each request that can create a job, and
// inserts the row when that request ends. By then the job is already followed
// and may even be over, so everything learned before is kept until the insert.
// A nil jobRow ignores all calls.
type jobRow struct {
	mm    *metricsMonitor
	task  hint.Task
	start time.Time // of the request that created the job

	mu sync.Mutex
	// created is when the job was. It is zero if the request made none.
	created   time.Time
	cancelled bool // the server was asked to stop the job
	status    hint.TaskStatus
	results   store.TaskResults
	queueMs   int
	duration  time.Duration
	errorMsg  string
	// refused is how the job ended if the server turns out to have refused
	// to cancel it.
	refused struct {
		status   hint.TaskStatus
		errorMsg string
	}
	// entry is the row as stored. Its ID is 0 until it is.
	entry ActivityLogEntry
}

type jobRowContextKey struct{}

func withJobRow(ctx context.Context, row *jobRow) context.Context {
	return context.WithValue(ctx, jobRowContextKey{}, row)
}

func jobRowFrom(ctx context.Context) *jobRow {
	row, _ := ctx.Value(jobRowContextKey{}).(*jobRow)
	return row
}

func (j *jobRow) jobCreated() {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.created = time.Now()
	j.status = hint.StatusQueued
	j.queueMs = -1
}

// tracked reports whether the request created a job.
func (j *jobRow) tracked() bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.created.IsZero()
}

// observe takes in a status of the job, given as the response it was read from.
func (j *jobRow) observe(status async.Status, body []byte) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.endedLocked() {
		return
	}
	switch status.State {
	case async.Queued:
		// A status that was read earlier can arrive later.
		return
	case async.Running:
		if j.status == hint.StatusRunning {
			return
		}
		j.status = hint.StatusRunning
	case async.Completed:
		j.status = hint.StatusCompleted
		j.results = usage.ReadResults(j.task, body)
	case async.Failed:
		if strings.HasPrefix(gjson.GetBytes(body, "status").String(), "cancel") {
			j.status = hint.StatusCancelled
		} else {
			j.failLocked(hint.StatusFailed, cmp.Or(extractErrorMessage(body), "the job failed"))
		}
	default:
		return
	}
	if j.endedLocked() {
		j.setTimesLocked(body)
	}
	j.saveLocked()
}

// setCancelled notes whether the server was asked to stop the job. It is set
// before asking, because the job can be gone before the server has answered, and
// taken back if the server refuses.
func (j *jobRow) setCancelled(cancelled bool) {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.cancelled = cancelled
	if !cancelled && j.refused.status != "" {
		j.status, j.errorMsg = j.refused.status, j.refused.errorMsg
		j.refused.status = ""
		j.saveLocked()
	}
}

// failLocked ends a job without a result, which is expected of a cancelled one.
func (j *jobRow) failLocked(status hint.TaskStatus, errorMsg string) {
	if j.cancelled {
		j.status = hint.StatusCancelled
		j.refused.status, j.refused.errorMsg = status, errorMsg
		return
	}
	j.status, j.errorMsg = status, errorMsg
}

// downloaded notes that the result was sent to the client, which means that the
// job completed even if no status said so yet.
func (j *jobRow) downloaded() { j.observe(async.Status{State: async.Completed}, nil) }

// ended reports whether nothing more can be learned about the job.
func (j *jobRow) ended() bool {
	if j == nil {
		return true
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.endedLocked()
}

// close ends the row of a job that is no longer followed.
func (j *jobRow) close() {
	if j == nil {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.endedLocked() {
		return
	}
	j.failLocked(hint.StatusInterrupted, "the job was lost before it finished")
	j.setTimesLocked(nil)
	j.saveLocked()
}

// insert stores the row that was started for the request.
func (j *jobRow) insert(entry ActivityLogEntry) (ActivityLogEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.fillLocked(&entry)
	stored, ok := j.mm.queueMetrics(entry)
	if !ok {
		return ActivityLogEntry{}, false
	}
	j.entry = stored
	if j.endedLocked() {
		j.mm.emitMetric(stored)
	}
	return stored, true
}

func (j *jobRow) endedLocked() bool {
	return j.status != hint.StatusQueued && j.status != hint.StatusRunning
}

// setTimesLocked measures the job. The status of an sd-server job has the exact
// times in milliseconds. Otherwise the end is when it was noticed.
func (j *jobRow) setTimesLocked(body []byte) {
	j.duration = time.Since(j.start)
	created := gjson.GetBytes(body, "created").Int()
	started := gjson.GetBytes(body, "started").Int()
	completed := gjson.GetBytes(body, "completed").Int()
	if created <= 0 {
		return
	}
	if started >= created {
		j.queueMs = int(started - created)
	}
	if completed >= created {
		j.duration = j.created.Sub(j.start) + time.Duration(completed-created)*time.Millisecond
	}
}

func (j *jobRow) fillLocked(entry *ActivityLogEntry) {
	entry.TaskStatus = string(j.status)
	entry.TaskResults = j.results
	entry.ErrorMsg = j.errorMsg
	entry.Tokens.QueueMs = j.queueMs
	if j.endedLocked() {
		entry.DurationMs = int(j.duration.Milliseconds())
	}
}

func (j *jobRow) saveLocked() {
	if j.entry.ID == 0 {
		return
	}
	j.fillLocked(&j.entry)
	if !j.mm.updateMetrics(j.entry) {
		return
	}
	// Unfinished rows are not listed, so there is nothing to refresh before.
	if j.endedLocked() {
		j.mm.emitMetric(j.entry)
	}
}
