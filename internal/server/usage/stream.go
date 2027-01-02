package usage

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/tidwall/gjson"
)

var (
	sseDataPrefix = []byte("data:")
	sseDone       = []byte("[DONE]")
)

// Stream reads usage from a server-sent event stream as it arrives, holding
// no more than the line being received.
type Stream struct {
	path     string
	start    time.Time
	upstream func() (u hint.Upstream, known bool)

	lastError string
	parser    usageParser // nil until the upstream is known
	buf       []byte      // received, not yet parsed
	scanned   int         // length of buf known to hold no newline
	err       error       // a parser panicked; the rest is ignored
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
	s.buf = nil
	u = s.parser.usage()
	u.StreamError = s.lastError
	if !u.Found && u.StreamError == "" {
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

// parseLine feeds a data: line to the parser. Other lines, the [DONE]
// terminator and invalid JSON are skipped.
func (s *Stream) parseLine(line []byte) {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), sseDataPrefix)
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, sseDone) || !gjson.ValidBytes(data) {
		return
	}
	ev := gjson.ParseBytes(data)
	s.lastError = streamError(ev)
	s.parser.event(ev)
}

// Only the top-level error counts. A later JSON event clears it.
func streamError(ev gjson.Result) string {
	if !strings.Contains(ev.Raw, `"error"`) {
		return ""
	}
	message := ev.Get("error")
	if message.IsObject() {
		message = message.Get("message")
	}
	if message.Type != gjson.String {
		return ""
	}
	return strings.TrimSpace(message.String())
}
