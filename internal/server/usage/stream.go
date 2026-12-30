package usage

import (
	"bytes"
	"fmt"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/tidwall/gjson"
)

// Only multiline assembly is capped. Complete JSON lines of any size
// still go straight to the parser.
const maxPendingEventBytes = 64 << 10

var (
	sseDataPrefix = []byte("data:")
	sseDone       = []byte("[DONE]")
)

// Stream reads usage from a server-sent event stream as it arrives, holding
// only the unfinished event once the upstream is known.
type Stream struct {
	path     string
	start    time.Time
	upstream func() (u hint.Upstream, known bool)

	parser  usageParser // nil until the upstream is known
	buf     []byte      // received, not yet parsed
	scanned int         // length of buf known to hold no newline
	pending []byte      // data fields of an unfinished multiline event
	err     error       // a parser panicked; the rest is ignored
}

// NewStream returns a Stream for a response to path, for a request that began
// at start. upstream names the server answering. It is asked on each Write
// until it is known, because llama-swap can start a response (the loading
// messages) before it has picked one; events are held until then. If it
// never is, Usage goes by the unknown value.
func NewStream(path string, start time.Time, upstream func() (u hint.Upstream, known bool)) *Stream {
	return &Stream{path: path, start: start, upstream: upstream}
}

// Write adds the next piece of the decoded (already decompressed) stream. It
// does not keep p, and never fails.
func (s *Stream) Write(p []byte) {
	if s.err != nil {
		return
	}
	defer s.recoverParser()
	s.buf = append(s.buf, p...)
	if s.parser == nil {
		u, known := s.upstream()
		if !known {
			return
		}
		s.parser = extractorFor(u).newParser(s.path, s.start)
	}
	s.parseLines()
}

// Usage returns what the stream reported. Call it once, after the last Write.
func (s *Stream) Usage() (u Usage, err error) {
	defer func() {
		if s.err != nil {
			u, err = Usage{}, s.err
		}
	}()
	defer s.recoverParser()
	if s.err != nil {
		return
	}
	if s.parser == nil {
		up, _ := s.upstream()
		s.parser = extractorFor(up).newParser(s.path, s.start)
	}
	s.parseLines()
	s.parseLine(s.buf)
	s.flushEvent()
	s.buf = nil
	s.pending = nil
	if u = s.parser.usage(); !u.Found {
		return Usage{}, fmt.Errorf("no valid JSON data found in stream")
	}
	return u, nil
}

// recoverParser keeps a parser bug from cutting off the response, which is
// still being sent while the stream is read.
func (s *Stream) recoverParser() {
	if r := recover(); r != nil {
		s.err = fmt.Errorf("usage parser panicked: %v", r)
		s.buf = nil
		s.pending = nil
	}
}

// parseLines parses the complete lines in buf and keeps the rest.
func (s *Stream) parseLines() {
	rest := s.buf
	for {
		nl := bytes.IndexByte(rest[s.scanned:], '\n')
		if nl < 0 {
			break
		}
		end := s.scanned + nl
		s.parseLine(rest[:end])
		rest = rest[end+1:]
		s.scanned = 0
	}
	s.scanned = len(rest)
	// Moving an unfinished line on every Write would make a long one cost the
	// square of its length.
	if len(rest) < len(s.buf) {
		s.buf = append(s.buf[:0], rest...)
	}
}

// parseLine handles complete JSON lines immediately, even when an upstream
// omits the blank separators between events.
func (s *Stream) parseLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		s.flushEvent()
		return
	}
	data, ok := bytes.CutPrefix(line, sseDataPrefix)
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, sseDone) {
		return
	}
	if len(s.pending) == 0 && s.parseData(data) {
		return
	}
	// A bad line followed by a stream without blank separators must not
	// turn the rest of the response into one growing event.
	if len(s.pending)+len(data)+1 > maxPendingEventBytes {
		s.flushEvent()
		s.pending = nil
		s.parseData(data)
		return
	}
	s.pending = append(s.pending, data...)
	s.pending = append(s.pending, '\n')
}

func (s *Stream) flushEvent() {
	if len(s.pending) == 0 {
		return
	}
	if !s.parseData(s.pending) {
		// A malformed line must not hide later complete JSON lines.
		for line := range bytes.Lines(s.pending) {
			s.parseData(line)
		}
	}
	s.pending = s.pending[:0]
}

func (s *Stream) parseData(data []byte) bool {
	if !gjson.ValidBytes(data) {
		return false
	}
	s.parser.event(gjson.ParseBytes(data))
	return true
}
