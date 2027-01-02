package logmon

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/event"
)

const DataEventID = 0x04

type DataEvent struct {
	Data     []byte
	sequence uint64
}

func (e DataEvent) Type() uint32 {
	return DataEventID
}

// circularBuffer is a fixed-size circular byte buffer that overwrites
// oldest data when full. It provides O(1) writes and O(n) reads.
type circularBuffer struct {
	data []byte
	head int
	size int
}

func newCircularBuffer(capacity int) *circularBuffer {
	return &circularBuffer{
		data: make([]byte, capacity),
		head: 0,
		size: 0,
	}
}

func (cb *circularBuffer) Write(p []byte) {
	if len(p) == 0 {
		return
	}

	cap := len(cb.data)

	if len(p) >= cap {
		copy(cb.data, p[len(p)-cap:])
		cb.head = 0
		cb.size = cap
		return
	}

	firstPart := cap - cb.head
	if firstPart >= len(p) {
		copy(cb.data[cb.head:], p)
		cb.head = (cb.head + len(p)) % cap
	} else {
		copy(cb.data[cb.head:], p[:firstPart])
		copy(cb.data[:len(p)-firstPart], p[firstPart:])
		cb.head = len(p) - firstPart
	}

	cb.size += len(p)
	if cb.size > cap {
		cb.size = cap
	}
}

func (cb *circularBuffer) GetHistory() []byte {
	if cb.size == 0 {
		return nil
	}

	result := make([]byte, cb.size)
	cap := len(cb.data)

	start := (cb.head - cb.size + cap) % cap

	if start+cb.size <= cap {
		copy(result, cb.data[start:start+cb.size])
	} else {
		firstPart := cap - start
		copy(result[:firstPart], cb.data[start:])
		copy(result[firstPart:], cb.data[:cb.size-firstPart])
	}

	return result
}

type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError

	BufferSize = 100 * 1024
)

type Monitor struct {
	eventbus *event.Dispatcher
	mu       sync.RWMutex
	buffer   *circularBuffer
	bufferMu sync.RWMutex

	stdout io.Writer

	// broadcastCh hands log data to a dedicated goroutine that owns the
	// (backpressuring) event bus. Write performs a non-blocking send so that
	// slow subscribers can never stall the upstream process's stdout drain.
	sequence      uint64 // guarded by bufferMu
	broadcastCh   chan DataEvent
	dropped       atomic.Uint64
	lastDrop      uint64 // guarded by bufferMu
	closed        bool   // guarded by bufferMu
	broadcastDone chan struct{}
	subscribers   int // guarded by bufferMu

	level      Level
	prefix     string
	timeFormat string
}

func New() *Monitor {
	return NewWriter(os.Stdout)
}

func NewWriter(stdout io.Writer) *Monitor {
	return &Monitor{stdout: stdout, level: LevelInfo}
}

func (w *Monitor) Write(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}

	n, err = w.stdout.Write(p)
	if err != nil {
		return n, err
	}

	w.bufferMu.Lock()
	if w.closed {
		w.bufferMu.Unlock()
		return n, nil
	}
	if w.buffer == nil {
		w.buffer = newCircularBuffer(BufferSize)
	}
	w.buffer.Write(p)
	w.sequence++
	if w.subscribers == 0 {
		w.bufferMu.Unlock()
		return n, nil
	}

	bufferCopy := make([]byte, len(p))
	copy(bufferCopy, p)
	select {
	case w.broadcastCh <- DataEvent{Data: bufferCopy, sequence: w.sequence}:
	default:
		// Subscribers (e.g. the web UI log stream) can't keep up. Drop the
		// live broadcast rather than block: for the upstream monitor Write
		// runs on the process's stdout drain, so blocking here stalls
		// llama.cpp itself (issue #875). GetHistory() still has the data for
		// reconnecting clients, and the dropped bytes are reported in-stream
		// below.
		w.lastDrop = w.sequence
		w.dropped.Add(uint64(len(p)))
	}
	w.bufferMu.Unlock()
	return n, nil
}

func (w *Monitor) GetHistory() []byte {
	w.bufferMu.RLock()
	defer w.bufferMu.RUnlock()
	if w.buffer == nil {
		return nil
	}
	return w.buffer.GetHistory()
}

// Clear releases the buffer memory, making it eligible for GC.
// The buffer will be lazily re-allocated on the next Write.
func (w *Monitor) Clear() {
	w.bufferMu.Lock()
	w.buffer = nil
	w.bufferMu.Unlock()
}

func (w *Monitor) OnLogData(callback func(data []byte)) context.CancelFunc {
	_, cancel := w.Subscribe(false, callback)
	return cancel
}

// Subscribe snapshots optional history and registers for subsequent writes in
// one critical section. The callback can run before the caller consumes history.
func (w *Monitor) Subscribe(includeHistory bool, callback func([]byte)) ([]byte, context.CancelFunc) {
	w.bufferMu.Lock()
	defer w.bufferMu.Unlock()
	if w.closed {
		return nil, func() {}
	}
	var history []byte
	if includeHistory && w.buffer != nil {
		history = w.buffer.GetHistory()
	}
	// Older writes may still be waiting for the broadcast goroutine.
	cutoff := w.sequence
	// Most model logs are never streamed. Start one broadcaster on
	// first use and keep it until Close, including across reconnects.
	if w.broadcastCh == nil {
		w.eventbus = event.NewDispatcherConfig(1000)
		w.broadcastCh = make(chan DataEvent, 1024)
		w.broadcastDone = make(chan struct{})
		go w.broadcastLoop()
	}
	w.subscribers++
	cancel := event.Subscribe(w.eventbus, func(e DataEvent) {
		if e.sequence > cutoff {
			callback(e.Data)
		}
	})
	return history, sync.OnceFunc(func() {
		cancel()
		w.bufferMu.Lock()
		w.subscribers--
		w.bufferMu.Unlock()
	})
}

// Close stops live broadcasts and releases history and queued log data.
// It is safe to call concurrently with Write, subscriptions and other Close
// calls. Later writes still reach stdout, but are not retained or broadcast.
func (w *Monitor) Close() error {
	w.bufferMu.Lock()
	if !w.closed {
		w.closed = true
		w.buffer = nil
		// Unblock a Publish waiting on a slow subscriber before joining the loop.
		if w.broadcastCh != nil {
			w.eventbus.Close()
			close(w.broadcastCh)
		}
	}
	w.bufferMu.Unlock()
	if w.broadcastDone != nil {
		<-w.broadcastDone
	}
	return nil
}

// broadcastLoop is the only place that publishes to the (backpressuring)
// event bus. If subscribers are slow it blocks here, never on Write. Before
// delivering a message it flushes any pending dropped-byte count as an
// in-stream marker so the UI shows where the gap is.
func (w *Monitor) broadcastLoop() {
	defer close(w.broadcastDone)
	for msg := range w.broadcastCh {
		if w.dropped.Load() != 0 {
			// Drops can be newer than the queued message that triggers this report.
			w.bufferMu.RLock()
			dropped, sequence := w.dropped.Swap(0), w.lastDrop
			w.bufferMu.RUnlock()
			notice := fmt.Appendf(nil, "\n— %d bytes dropped —\n", dropped)
			event.Publish(w.eventbus, DataEvent{Data: notice, sequence: sequence})
		}
		event.Publish(w.eventbus, msg)
	}
}

func (w *Monitor) SetPrefix(prefix string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prefix = prefix
}

func (w *Monitor) SetLogLevel(level Level) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.level = level
}

func (w *Monitor) SetLogTimeFormat(timeFormat string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timeFormat = timeFormat
}

func (w *Monitor) formatMessage(level string, msg string) []byte {
	prefix := ""
	if w.prefix != "" {
		prefix = fmt.Sprintf("[%s] ", w.prefix)
	}
	timestamp := ""
	if w.timeFormat != "" {
		timestamp = fmt.Sprintf("%s ", time.Now().Format(w.timeFormat))
	}
	return fmt.Appendf(nil, "%s%s[%s] %s\n", timestamp, prefix, level, msg)
}

func (w *Monitor) log(level Level, msg string) {
	if level < w.level {
		return
	}
	w.Write(w.formatMessage(level.String(), msg))
}

func (w *Monitor) Debug(msg string) { w.log(LevelDebug, msg) }
func (w *Monitor) Info(msg string)  { w.log(LevelInfo, msg) }
func (w *Monitor) Warn(msg string)  { w.log(LevelWarn, msg) }
func (w *Monitor) Error(msg string) { w.log(LevelError, msg) }

func (w *Monitor) Debugf(format string, args ...any) {
	w.log(LevelDebug, fmt.Sprintf(format, args...))
}

func (w *Monitor) Infof(format string, args ...any) {
	w.log(LevelInfo, fmt.Sprintf(format, args...))
}

func (w *Monitor) Warnf(format string, args ...any) {
	w.log(LevelWarn, fmt.Sprintf(format, args...))
}

func (w *Monitor) Errorf(format string, args ...any) {
	w.log(LevelError, fmt.Sprintf(format, args...))
}

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarn:
		return "WARN"
	case LevelError:
		return "ERROR"
	default:
		return "UNKNOWN"
	}
}
