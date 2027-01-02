package logmon

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// StreamID names one of a Group's log streams.
type StreamID string

// Stream IDs accepted by Group.Stream.
const (
	StreamProxy    StreamID = "proxy"
	StreamUpstream StreamID = "upstream"
	StreamHTTP     StreamID = "http"
)

// Group holds llama-swap's log streams. Each stream keeps its own history and
// subscribers. Streams selected for stdout also write into MuxLogs, which
// holds the combined history served by GET /logs and /logs/stream.
type Group struct {
	MuxLogs      *Monitor
	ProxyLogs    *Monitor
	UpstreamLogs *Monitor
	HttpLogs     *Monitor
	pipe         *pipeMirror
}

// stdoutMirror copies logs to stdout on a best-effort basis. Returning a
// write error to os/exec stops the pipe drain and can kill the model on
// its next log line. Keep the full history and try stdout again next time.
type stdoutMirror struct{ out io.Writer }

func (m stdoutMirror) Write(p []byte) (int, error) {
	_, _ = m.out.Write(p)
	return len(p), nil
}

// NewGroup builds the log streams. The proxy, upstream and http flags choose
// which streams are copied to stdout through MuxLogs; the others are only
// kept in their own history. MuxLogs discards its output when no stream is
// selected.
func NewGroup(stdout io.Writer, proxy, upstream, http bool) *Group {
	var pipe *pipeMirror
	muxOut := io.Discard
	if proxy || upstream || http {
		if f, ok := stdout.(*os.File); ok {
			if info, err := f.Stat(); err == nil && info.Mode()&os.ModeNamedPipe != 0 {
				pipe = &pipeMirror{out: f, pending: newCircularBuffer(1 << 20)}
				stdout = pipe
			}
		}
		muxOut = stdoutMirror{stdout}
	}
	mux := NewWriter(muxOut)

	out := func(enabled bool) io.Writer {
		if enabled {
			return mux
		}
		return io.Discard
	}

	return &Group{
		pipe:         pipe,
		MuxLogs:      mux,
		ProxyLogs:    NewWriter(out(proxy)),
		UpstreamLogs: NewWriter(out(upstream)),
		HttpLogs:     NewWriter(out(http)),
	}
}

// Stream returns the monitor for a stream ID.
func (g *Group) Stream(id StreamID) (*Monitor, bool) {
	switch id {
	case StreamProxy:
		return g.ProxyLogs, true
	case StreamUpstream:
		return g.UpstreamLogs, true
	case StreamHTTP:
		return g.HttpLogs, true
	default:
		return nil, false
	}
}

// SetLogLevel sets the log level of the proxy, upstream and http streams.
func (g *Group) SetLogLevel(level Level) {
	for _, m := range g.streams() {
		m.SetLogLevel(level)
	}
}

// SetLogTimeFormat sets the timestamp format of the proxy, upstream and http
// streams.
func (g *Group) SetLogTimeFormat(timeFormat string) {
	for _, m := range g.streams() {
		m.SetLogTimeFormat(timeFormat)
	}
}

func (g *Group) streams() []*Monitor {
	return []*Monitor{g.ProxyLogs, g.UpstreamLogs, g.HttpLogs}
}

// A slow stdout pipe must not stop os/exec from draining a model's logs.
// Keep the newest bytes in a bounded queue, separate from log history.
// At most one batch is in flight and only the drain writes to the pipe.
type pipeMirror struct {
	out     io.Writer
	mu      sync.Mutex
	pending *circularBuffer
	dropped int64
	done    chan struct{}
}

func (m *pipeMirror) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	before := m.pending.size
	m.pending.Write(p)
	m.dropped += int64(before) + int64(len(p)) - int64(m.pending.size)
	if m.done == nil {
		m.done = make(chan struct{})
		go m.drain()
	}
	return len(p), nil
}

func (m *pipeMirror) drain() {
	m.mu.Lock()
	for m.pending.size > 0 {
		data, dropped := m.pending.GetHistory(), m.dropped
		m.pending.size, m.dropped = 0, 0
		m.mu.Unlock()
		if dropped > 0 {
			fmt.Fprintf(m.out, "\n[WARN] slow stdout pipe dropped %d log bytes\n", dropped)
		}
		m.out.Write(data)
		m.mu.Lock()
	}
	close(m.done)
	m.done = nil
	m.mu.Unlock()
}

// FlushStdout waits for pending pipe output at shutdown, up to timeout.
func (g *Group) FlushStdout(timeout time.Duration) {
	if g.pipe == nil {
		return
	}
	g.pipe.mu.Lock()
	done := g.pipe.done
	g.pipe.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(timeout):
		}
	}
}
