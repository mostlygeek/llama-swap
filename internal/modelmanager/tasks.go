package modelmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

type TaskState string

const (
	TaskQueued      TaskState = "queued"
	TaskRunning     TaskState = "running"
	TaskDone        TaskState = "done"
	TaskFailed      TaskState = "failed"
	TaskCancelled   TaskState = "cancelled"
	TaskPaused      TaskState = "paused"
	TaskInterrupted TaskState = "interrupted"
)

// Task is one queued unit of work. One disk task runs at a time; configuration
// tasks are also serialized and can wait for server idleness.
type Task struct {
	ID                  string          `json:"id"`
	Kind                string          `json:"kind"` // download
	Title               string          `json:"title"`
	Path                string          `json:"path,omitempty"` // the local file a move or delete works on
	DiskPath            string          `json:"diskPath,omitempty"`
	ReservedBytes       int64           `json:"reservedBytes,omitempty"`
	Resume              *DownloadResume `json:"resume,omitempty"`
	Paused              bool            `json:"-"`
	DiscardPartial      bool            `json:"-"`
	MoveSourceDir       string          `json:"moveSourceDir,omitempty"`
	MoveTargetDir       string          `json:"moveTargetDir,omitempty"`
	MovePath            string          `json:"movePath,omitempty"`
	MoveSourcePaths     []string        `json:"moveSourcePaths,omitempty"`
	MovePartPaths       []string        `json:"movePartPaths,omitempty"`
	MoveInstalledPaths  []string        `json:"moveInstalledPaths,omitempty"`
	MovePhase           string          `json:"movePhase,omitempty"`
	MoveFinishAvailable bool            `json:"moveFinishAvailable,omitempty"`
	lastPersist         time.Time
	diskSlotHeld        bool
	Actor               string    `json:"actor"`
	Committing          bool      `json:"committing,omitempty"`
	State               TaskState `json:"state"`
	Error               string    `json:"error,omitempty"`
	BytesDone           int64     `json:"bytesDone"`
	BytesTotal          int64     `json:"bytesTotal"`
	Speed               float64   `json:"bytesPerSec"`
	Message             string    `json:"message"`
	Warning             string    `json:"warning,omitempty"` // kept when the task ends, unlike Message
	Result              any       `json:"result,omitempty"`
	Created             time.Time `json:"created"`
	Started             time.Time `json:"started,omitzero"`
	Finished            time.Time `json:"finished,omitzero"`

	run    func(ctx context.Context, t *Task) (any, error)
	cancel context.CancelFunc
}

// DownloadResume contains only public model coordinates. Authentication is
// resolved again from the current manager configuration when resumed.
type DownloadResume struct {
	Repo   string         `json:"repo"`
	SHA    string         `json:"sha"`
	Quant  string         `json:"quant"`
	MMProj string         `json:"mmproj,omitempty"`
	Dir    string         `json:"dir"`
	Files  []DownloadPart `json:"files"`
}

type DownloadPart struct {
	File   string `json:"file"`
	Dest   string `json:"dest"`
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

type taskQueue struct {
	mu             sync.Mutex
	tasks          map[string]*Task
	order          []string
	next           int
	wake           chan struct{}
	notify         func(t Task) // audit hook on completion
	diskRunning    bool
	configRunning  bool
	diskChanged    chan struct{}
	diskWaiters    []*Task
	storagePath    string
	persistWake    chan struct{}
	persistLatest  []byte
	persistWaiters []chan error
	persistStop    chan struct{}
	persistWriter  func([]byte) error
	persistError   string
	persistClosed  bool
	discardParts   func(Task)
}

func newTaskQueue(notify func(Task)) *taskQueue {
	return newTaskQueueAt("", notify)
}

func newTaskQueueAt(path string, notify func(Task)) *taskQueue {
	q := &taskQueue{tasks: map[string]*Task{}, wake: make(chan struct{}, 1), diskChanged: make(chan struct{}, 1), notify: notify, storagePath: path, persistWake: make(chan struct{}, 1), persistStop: make(chan struct{})}
	q.persistWriter = q.writeSnapshot
	q.load()
	go q.loop()
	if path != "" {
		go q.persistLoop()
	}
	return q
}

func (q *taskQueue) load() {
	if q.storagePath == "" {
		return
	}
	b, err := os.ReadFile(q.storagePath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		q.setPersistError(fmt.Errorf("read task queue: %w", err))
		return
	}
	var saved struct {
		Next  int    `json:"next"`
		Tasks []Task `json:"tasks"`
	}
	if err := json.Unmarshal(b, &saved); err != nil {
		backup := q.storagePath + ".corrupt-" + time.Now().Format("20060102-150405")
		if renameErr := os.Rename(q.storagePath, backup); renameErr != nil {
			q.setPersistError(fmt.Errorf("task queue is corrupt and could not be quarantined: %w", renameErr))
		} else {
			q.setPersistError(fmt.Errorf("task queue was corrupt; saved as %s", filepath.Base(backup)))
		}
		return
	}
	q.next = saved.Next
	for i := range saved.Tasks {
		task := saved.Tasks[i]
		if task.State == TaskRunning || task.State == TaskQueued {
			task.State, task.Error = TaskInterrupted, "interrupted by server restart"
			task.Finished = time.Now()
		}
		task.run, task.cancel, task.diskSlotHeld = nil, nil, false
		q.tasks[task.ID] = &task
		q.order = append(q.order, task.ID)
	}
}

func (q *taskQueue) persistLocked() {
	if q.storagePath == "" || q.persistClosed {
		return
	}
	tasks := make([]Task, 0, len(q.order))
	for _, id := range q.order {
		if task := q.tasks[id]; task != nil {
			tasks = append(tasks, *task)
		}
	}
	b, err := json.Marshal(struct {
		Next  int    `json:"next"`
		Tasks []Task `json:"tasks"`
	}{q.next, tasks})
	if err != nil {
		return
	}
	q.persistLatest = b
	select {
	case q.persistWake <- struct{}{}:
	default:
	}
}

func (q *taskQueue) flushPersist() error {
	if q.storagePath == "" {
		return nil
	}
	done := make(chan error, 1)
	q.mu.Lock()
	if q.persistClosed {
		q.mu.Unlock()
		return nil
	}
	q.persistWaiters = append(q.persistWaiters, done)
	select {
	case q.persistWake <- struct{}{}:
	default:
	}
	q.mu.Unlock()
	return <-done
}

func (q *taskQueue) closePersistence() {
	if q.storagePath == "" {
		return
	}
	q.mu.Lock()
	if q.persistClosed {
		q.mu.Unlock()
		return
	}
	q.persistLocked()
	done := make(chan error, 1)
	q.persistWaiters = append(q.persistWaiters, done)
	select {
	case q.persistWake <- struct{}{}:
	default:
	}
	q.persistClosed = true
	q.mu.Unlock()
	<-done
	close(q.persistStop)
}

func (q *taskQueue) persistLoop() {
	for {
		select {
		case <-q.persistStop:
			return
		case <-q.persistWake:
		}
		q.mu.Lock()
		data, waiters := q.persistLatest, q.persistWaiters
		q.persistLatest, q.persistWaiters = nil, nil
		q.mu.Unlock()
		var err error
		if len(data) > 0 {
			err = q.persistWriter(data)
		}
		if err != nil {
			q.setPersistError(err)
		} else if len(data) > 0 {
			q.mu.Lock()
			q.persistError = ""
			q.mu.Unlock()
		}
		for _, done := range waiters {
			done <- err
		}
	}
}

func (q *taskQueue) writeSnapshot(data []byte) error {
	if err := os.MkdirAll(filepath.Dir(q.storagePath), 0o700); err != nil {
		return fmt.Errorf("create task queue directory: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(q.storagePath), ".manager-tasks-*.tmp")
	if err != nil {
		return fmt.Errorf("create task queue snapshot: %w", err)
	}
	name := f.Name()
	defer os.Remove(name)
	if chmodErr := f.Chmod(0o600); chmodErr != nil {
		f.Close()
		return fmt.Errorf("secure task queue snapshot: %w", chmodErr)
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(name, q.storagePath)
	}
	if err != nil {
		return fmt.Errorf("save task queue: %w", err)
	}
	return nil
}

func (q *taskQueue) setPersistError(err error) {
	q.mu.Lock()
	first := q.persistError == ""
	q.persistError = err.Error()
	q.mu.Unlock()
	if first && q.notify != nil {
		q.notify(Task{Kind: "queue-error", Title: "Task queue storage", State: TaskFailed, Error: err.Error()})
	}
}

// maxPending bounds queued and running tasks; finished ones are history.
const maxPending = 32

var (
	errQueueFull = errors.New("too many pending tasks; retry when some finish")
	errBusy      = errors.New("a task already works on this file")
	errDiskSpace = errors.New("not enough unreserved disk space")
)

func (q *taskQueue) add(kind, title, actor string, run func(ctx context.Context, t *Task) (any, error)) (Task, error) {
	return q.addFor("", kind, title, actor, run)
}

// addFor queues a task on a local file unless a queued or running task
// already works on it; then it returns that task and errBusy.
func (q *taskQueue) addFor(path, kind, title, actor string, run func(ctx context.Context, t *Task) (any, error)) (Task, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.addLocked(path, "", 0, kind, title, actor, run)
}

func (q *taskQueue) addDisk(filePath, diskPath string, free, margin, bytes int64, kind, title, actor string, run func(context.Context, *Task) (any, error)) (Task, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var reserved int64
	for _, task := range q.tasks {
		if task.DiskPath == diskPath && reservesDiskSpace(*task) {
			reserved += task.ReservedBytes
		}
	}
	if bytes < 0 || free-reserved-bytes < margin {
		return Task{}, errDiskSpace
	}
	return q.addLocked(filePath, diskPath, bytes, kind, title, actor, run)
}

func reservesDiskSpace(task Task) bool {
	return task.ReservedBytes > 0 && (task.State == TaskQueued || task.State == TaskRunning || task.State == TaskPaused || task.State == TaskInterrupted)
}

func (q *taskQueue) canResumeDisk(id string, free, margin int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	task, ok := q.tasks[id]
	if !ok || task.Resume == nil || task.DiskPath == "" {
		return false
	}
	var reserved int64
	for otherID, other := range q.tasks {
		if otherID != id && other.DiskPath == task.DiskPath && reservesDiskSpace(*other) {
			reserved += other.ReservedBytes
		}
	}
	return free-reserved-task.ReservedBytes >= margin
}

func (q *taskQueue) addLocked(path, diskPath string, reserve int64, kind, title, actor string, run func(context.Context, *Task) (any, error)) (Task, error) {
	pending := 0
	for _, t := range q.tasks {
		if t.State == TaskQueued || t.State == TaskRunning {
			if path != "" && t.Path == path {
				return *t, errBusy
			}
			pending++
		}
	}
	if pending >= maxPending {
		return Task{}, errQueueFull
	}
	q.next++
	t := &Task{ID: strconv.Itoa(q.next), Kind: kind, Title: title, Path: path, DiskPath: diskPath, ReservedBytes: reserve, Actor: actor, State: TaskQueued, Created: time.Now(), run: run}
	q.tasks[t.ID] = t
	q.order = append(q.order, t.ID)
	if len(q.order) > 100 { // keep the list short; finished tasks only
		for i, id := range q.order {
			if s := q.tasks[id].State; s != TaskQueued && s != TaskRunning {
				delete(q.tasks, id)
				q.order = append(q.order[:i], q.order[i+1:]...)
				break
			}
		}
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
	q.persistLocked()
	return *t, nil
}

// writeQueueErr answers a task the queue did not take.
func writeQueueErr(w http.ResponseWriter, t Task, err error) {
	if errors.Is(err, errDiskSpace) {
		writeErr(w, http.StatusInsufficientStorage, err)
		return
	}
	if errors.Is(err, errBusy) {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s is busy: %s", filepath.Base(t.Path), t.Title))
		return
	}
	w.Header().Set("Retry-After", "30")
	writeErr(w, http.StatusTooManyRequests, err)
}

func (q *taskQueue) list() []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Task, 0, len(q.order))
	for _, id := range q.order {
		out = append(out, *q.tasks[id])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	if q.persistError != "" {
		out = append(out, Task{ID: "queue-storage-error", Kind: "queue-error", Title: "Task queue storage", State: TaskFailed, Error: q.persistError})
	}
	return out
}

func (q *taskQueue) get(id string) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[id]
	if !ok {
		return Task{}, false
	}
	return *t, true
}

func (q *taskQueue) busy() bool { return q.active("") }

// active reports a queued or running task of kind ("" for any).
func (q *taskQueue) active(kind string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range q.tasks {
		if (kind == "" || t.Kind == kind) && (t.State == TaskQueued || t.State == TaskRunning) {
			return true
		}
	}
	return false
}

func (q *taskQueue) cancel(id string) bool {
	return q.cancelWithOption(id, false)
}

func (q *taskQueue) cancelWithOption(id string, discard bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[id]
	if !ok {
		return false
	}
	switch t.State {
	case TaskQueued:
		t.DiscardPartial = discard
		t.State, t.Finished = TaskCancelled, time.Now()
		if t.Resume == nil {
			t.run = nil
		}
		q.signalDisk()
		q.signalDisk()
		select {
		case q.wake <- struct{}{}:
		default:
		}
	case TaskRunning:
		if t.Committing || t.cancel == nil {
			return false
		}
		t.DiscardPartial = discard
		t.cancel()
	default:
		return false
	}
	q.persistLocked()
	return true
}

func (q *taskQueue) pause(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[id]
	if !ok || t.Kind != "download" || t.Resume == nil {
		return false
	}
	switch t.State {
	case TaskQueued:
		t.State, t.Finished = TaskPaused, time.Now()
	case TaskRunning:
		if t.Committing || t.cancel == nil {
			return false
		}
		t.Paused = true
		t.cancel()
	default:
		return false
	}
	q.persistLocked()
	return true
}

func (q *taskQueue) resume(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[id]
	if !ok || t.Kind != "download" || t.Resume == nil || t.run == nil ||
		(t.State != TaskPaused && t.State != TaskCancelled && t.State != TaskFailed && t.State != TaskInterrupted) {
		return false
	}
	t.State, t.Error, t.Message = TaskQueued, "", ""
	t.Finished = time.Time{}
	t.BytesDone, t.Speed = 0, 0
	t.Paused = false
	q.signalDispatch()
	q.persistLocked()
	return true
}

func (q *taskQueue) retryMove(id string, run func(context.Context, *Task) (any, error)) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[id]
	if !ok || t.Kind != "move" || (t.State != TaskInterrupted && t.State != TaskFailed) || !t.MoveFinishAvailable {
		return false
	}
	t.State, t.Error, t.Message = TaskQueued, "", ""
	t.Finished, t.run = time.Time{}, run
	q.signalDispatch()
	q.persistLocked()
	return true
}

func (q *taskQueue) attachResume(id, diskPath string, reserve int64, run func(context.Context, *Task) (any, error)) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[id]
	if !ok || t.Resume == nil || t.State == TaskRunning || t.State == TaskDone {
		return false
	}
	t.DiskPath, t.ReservedBytes, t.run = diskPath, reserve, run
	q.persistLocked()
	return true
}

// commit makes t non-cancellable unless a cancellation already won.
func (q *taskQueue) commit(ctx context.Context, t *Task) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	t.Committing = true
	return nil
}

func (q *taskQueue) update(t *Task, f func(t *Task)) {
	q.mu.Lock()
	f(t)
	if t.lastPersist.IsZero() || time.Since(t.lastPersist) >= 10*time.Second {
		q.persistLocked()
		t.lastPersist = time.Now()
	}
	q.mu.Unlock()
}

func (q *taskQueue) updateID(id string, f func(*Task)) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[id]
	if ok {
		f(t)
		q.persistLocked()
	}
	return ok
}

func (q *taskQueue) loop() {
	for range q.wake {
		q.dispatch()
	}
}

func diskTask(kind string) bool {
	return kind == "download" || kind == "move" || kind == "delete" || kind == "storage-scan"
}

func (q *taskQueue) dispatch() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range q.order {
		t := q.tasks[id]
		if t.State != TaskQueued || diskTask(t.Kind) && (q.diskRunning || len(q.diskWaiters) > 0) || !diskTask(t.Kind) && q.configRunning {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.State, t.Started, t.cancel = TaskRunning, time.Now(), cancel
		if diskTask(t.Kind) {
			q.diskRunning = true
			t.diskSlotHeld = true
		} else {
			q.configRunning = true
		}
		go q.runTask(ctx, cancel, t)
	}
	q.persistLocked()
}

func (q *taskQueue) runTask(ctx context.Context, cancel context.CancelFunc, t *Task) {
	res, err := t.run(ctx, t)
	cancelled := ctx.Err() != nil
	cancel()
	q.mu.Lock()
	if res == nil && t.Committing {
		res = t.Result
	}
	finalState, finalError := TaskDone, ""
	if t.State == TaskDone || t.Resume == nil {
		t.run = nil
	}
	switch {
	case cancelled && errors.Is(err, context.Canceled):
		if t.Paused {
			finalState, finalError = TaskPaused, "paused"
		} else {
			finalState, finalError = TaskCancelled, "cancelled"
		}
	case err != nil:
		finalState, finalError = TaskFailed, err.Error()
	}
	if t.Committing {
		t.Message = ""
		t.Committing = false
	}
	if t.diskSlotHeld {
		q.diskRunning = false
		t.diskSlotHeld = false
		q.signalDisk()
	} else if !diskTask(t.Kind) {
		q.configRunning = false
	}
	t.State, t.Error, t.Finished, t.Result, t.cancel = finalState, finalError, time.Now(), res, nil
	snapshot := *t
	q.persistLocked()
	q.mu.Unlock()
	_ = q.flushPersist()
	if snapshot.DiscardPartial && snapshot.Resume != nil && q.discardParts != nil {
		q.discardParts(snapshot)
	}
	if q.notify != nil {
		q.notify(snapshot)
	}
	q.signalDispatch()
}

func (q *taskQueue) signalDispatch() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}
func (q *taskQueue) signalDisk() {
	select {
	case q.diskChanged <- struct{}{}:
	default:
	}
}

// yieldDisk releases the single disk turn while a disk task waits for the
// server to become idle. The task must reacquire it before any later file I/O.
func (q *taskQueue) yieldDisk(t *Task) {
	q.mu.Lock()
	if t.diskSlotHeld {
		t.diskSlotHeld = false
		q.diskRunning = false
	}
	q.mu.Unlock()
	q.signalDisk()
	q.signalDispatch()
}

func (q *taskQueue) acquireDisk(ctx context.Context, t *Task) error {
	q.mu.Lock()
	if t.diskSlotHeld {
		q.mu.Unlock()
		return nil
	}
	q.diskWaiters = append(q.diskWaiters, t)
	q.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			q.mu.Lock()
			q.removeDiskWaiterLocked(t)
			q.mu.Unlock()
			q.signalDisk()
			q.signalDispatch()
			return err
		}
		q.mu.Lock()
		if !q.diskRunning && len(q.diskWaiters) > 0 && q.diskWaiters[0] == t {
			q.diskWaiters = q.diskWaiters[1:]
			q.diskRunning, t.diskSlotHeld = true, true
			q.mu.Unlock()
			return nil
		}
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-q.diskChanged:
		}
	}
}

func (q *taskQueue) removeDiskWaiterLocked(t *Task) {
	for i, waiter := range q.diskWaiters {
		if waiter == t {
			q.diskWaiters = append(q.diskWaiters[:i], q.diskWaiters[i+1:]...)
			return
		}
	}
}

// downloadFile fetches url into dest, resuming a revision-specific partial file with a Range
// request and checking size and, when known, the LFS sha256. An interrupted
// download keeps its .part for the next attempt; nothing is ever deleted.
func partialPath(dest, url string) string { return dest + "." + sha([]byte(url))[:16] + ".part" }

type installedWarning struct{ err error }

func (w installedWarning) Error() string {
	return "installed, but could not remove the partial file: " + w.err.Error()
}

func downloadFile(ctx context.Context, c *hfClient, url, dest string, size int64, sum string, progress func(n int64)) error {
	return downloadWithRetry(ctx, c, url, filepath.Dir(dest), dest, size, sum, 0, progress, nil)
}

func downloadWithRetry(ctx context.Context, c *hfClient, url, base, dest string, size int64, sum string, limitMBps float64, progress func(int64), commit func() error) error {
	return downloadWithRetryBudget(ctx, c, url, base, dest, size, sum, limitMBps, progress, commit, &downloadRetryBudget{highest: -1}, 0)
}

type downloadRetryBudget struct {
	failures    int
	consecutive int
	highest     int64
}

func downloadWithRetryBudget(ctx context.Context, c *hfClient, url, base, dest string, size int64, sum string, limitMBps float64, progress func(int64), commit func() error, budget *downloadRetryBudget, offset int64) error {
	for {
		advanced := false
		wrappedProgress := func(n int64) {
			if offset+n > budget.highest {
				budget.highest = offset + n
				advanced = true
			}
			if progress != nil {
				progress(n)
			}
		}
		err := downloadUnderRate(ctx, c, url, base, dest, size, sum, limitMBps, wrappedProgress, commit)
		if err == nil {
			budget.failures, budget.consecutive = 0, 0
			return nil
		}
		if errors.Is(err, context.Canceled) {
			return err
		}
		var status downloadHTTPError
		var network net.Error
		incomplete := errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
		var short downloadIncompleteError
		incomplete = incomplete || errors.As(err, &short)
		if !errors.As(err, &status) && !errors.As(err, &network) && !incomplete {
			return err
		}
		if errors.As(err, &status) && status.Code != http.StatusTooManyRequests && status.Code < 500 {
			return err
		}
		budget.failures++
		if budget.failures >= 20 {
			return fmt.Errorf("download failed after 20 failed attempts: %w", err)
		}
		if advanced {
			budget.consecutive = 0
		} else {
			budget.consecutive++
		}
		delay := 100 * time.Millisecond << min(budget.consecutive, 3)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

type downloadIncompleteError struct {
	File      string
	Got, Want int64
}

func (e downloadIncompleteError) Error() string {
	return fmt.Sprintf("%s: got %d bytes, expected %d", e.File, e.Got, e.Want)
}

type downloadHTTPError struct {
	Code int
	File string
}

func (e downloadHTTPError) Error() string { return fmt.Sprintf("download %s: HTTP %d", e.File, e.Code) }

// commit, when set, replaces the last cancellation check before installing.
func downloadUnder(ctx context.Context, c *hfClient, url, base, dest string, size int64, sum string, progress func(int64), commit func() error) error {
	return downloadUnderRate(ctx, c, url, base, dest, size, sum, 0, progress, commit)
}

func downloadUnderRate(ctx context.Context, c *hfClient, url, base, dest string, size int64, sum string, limitMBps float64, progress func(int64), commit func() error) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	final, err := filepath.Rel(base, dest)
	if err != nil || !filepath.IsLocal(final) {
		return errOutside
	}
	name := partialPath(final, url)
	if commit == nil {
		commit = ctx.Err
	}
	if fi, err := root.Lstat(final); err == nil {
		if fi.Mode().IsRegular() && fi.Size() == size {
			// Equal size alone may be another revision of the file.
			if sum == "" {
				return fmt.Errorf("%s already exists and has no checksum to verify it; delete it to download again", filepath.Base(dest))
			}
			file, err := root.Open(final)
			if err != nil {
				return err
			}
			defer file.Close()
			h := sha256.New()
			if _, err = io.Copy(h, contextReader{ctx, file}); err != nil {
				return err
			}
			if err = checkSum(h, sum); err != nil {
				return err
			}
			if err := commit(); err != nil {
				return err
			}
			progress(size)
			if partial, err := root.Lstat(name); err == nil && os.SameFile(fi, partial) {
				if err := root.Remove(name); err != nil {
					return installedWarning{err}
				}
			}
			return nil
		}
		return fmt.Errorf("%s already exists with a different size", filepath.Base(dest))
	}
	if err := root.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return err
	}

	if fi, err := root.Lstat(name); err == nil && !fi.Mode().IsRegular() {
		return errOutside
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return errOutside
	}
	if fi, err := root.Lstat(name); err != nil || !os.SameFile(opened, fi) {
		return errOutside
	}
	h := sha256.New()
	have, err := io.Copy(h, contextReader{ctx, f}) // re-hash what an earlier attempt left
	if err != nil {
		return err
	}
	if have > size {
		return fmt.Errorf("%s: .part larger than the remote file", filepath.Base(dest))
	}
	progress(have)

	if have < size {
		resp, err := c.get(ctx, url, map[string]string{"Range": fmt.Sprintf("bytes=%d-", have)})
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusPartialContent:
			if resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", have, size-1, size) {
				return fmt.Errorf("unexpected Content-Range for %s", filepath.Base(dest))
			}
		case resp.StatusCode == http.StatusOK && have == 0:
		case resp.StatusCode == http.StatusOK:
			// Server ignored Range: start over in the same file.
			if err := f.Truncate(0); err != nil {
				return err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return err
			}
			h, have = sha256.New(), 0
			progress(0)
		default:
			return downloadHTTPError{Code: resp.StatusCode, File: filepath.Base(dest)}
		}
		w := io.MultiWriter(f, h)
		buf := make([]byte, 1<<20)
		started, throttled := time.Now(), int64(0)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if int64(n) > size-have {
					return fmt.Errorf("download exceeds expected file size")
				}
				if _, err := w.Write(buf[:n]); err != nil {
					return err
				}
				have += int64(n)
				throttled += int64(n)
				progress(have)
				if limitMBps > 0 {
					want := time.Duration(float64(throttled) / (limitMBps * 1_000_000) * float64(time.Second))
					if wait := want - time.Since(started); wait > 0 {
						timer := time.NewTimer(wait)
						select {
						case <-ctx.Done():
							timer.Stop()
							return ctx.Err()
						case <-timer.C:
						}
					}
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				return rerr
			}
		}
	}
	if have != size {
		return downloadIncompleteError{File: filepath.Base(dest), Got: have, Want: size}
	}
	if err := checkSum(h, sum); err != nil {
		bad := name + ".bad-" + time.Now().Format("20060102-150405.000000000")
		if moveErr := root.Rename(name, bad); moveErr != nil {
			return fmt.Errorf("%w; cannot quarantine partial file: %v", err, moveErr)
		}
		return fmt.Errorf("%s: %v (kept as %s)", filepath.Base(dest), err, filepath.Base(bad))
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	if fi, err := root.Lstat(name); err != nil || !os.SameFile(opened, fi) {
		return errOutside
	}
	if err := f.Close(); err != nil {
		return err
	}
	linked, err := install(root, name, final)
	if err != nil {
		return err
	}
	if linked {
		if err := root.Remove(name); err != nil {
			return installedWarning{err}
		}
	}
	return nil
}

// install puts part at final without replacing an existing file. It links,
// so a file that appears at final makes it fail; on filesystems without hard
// links (exFAT, FAT32) it first claims the name with O_EXCL, then renames
// part over that empty placeholder. It reports whether part still exists.
// linkFile is root.Link; tests replace it to act as a filesystem without links.
var linkFile = (*os.Root).Link

func install(root *os.Root, part, final string) (linked bool, err error) {
	err = linkFile(root, part, final)
	if err == nil || !(errors.Is(err, errors.ErrUnsupported) || errors.Is(err, os.ErrPermission)) {
		return err == nil, err
	}
	claim, err := root.OpenFile(final, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, fs.ErrExist) {
		info, statErr := root.Lstat(final)
		if statErr == nil && info.Mode().IsRegular() && info.Size() == 0 {
			if removeErr := root.Remove(final); removeErr != nil {
				return false, removeErr
			}
			return install(root, part, final)
		}
		if statErr != nil {
			return false, statErr
		}
		return false, fmt.Errorf("%s already exists", filepath.Base(final))
	}
	if err != nil {
		return false, err
	}
	if err := claim.Close(); err != nil {
		_ = root.Remove(final)
		return false, err
	}
	if err := root.Rename(part, final); err != nil {
		root.Remove(final)
		return false, err
	}
	return false, nil
}

func checkSum(h hash.Hash, want string) error {
	if want == "" {
		return nil
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("sha256 mismatch")
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func downloadedBytes(path, url string, size int64) (int64, error) {
	for _, file := range []string{path, partialPath(path, url)} {
		fi, err := os.Lstat(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if !fi.Mode().IsRegular() || fi.Size() > size || file == path && fi.Size() != size {
			return 0, fmt.Errorf("invalid download target: %s", filepath.Base(file))
		}
		return fi.Size(), nil
	}
	return 0, nil
}
