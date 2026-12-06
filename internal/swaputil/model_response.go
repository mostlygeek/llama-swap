package swaputil

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type responseModelKey struct{}

type responseModelNames struct {
	client   string
	upstream []string
}

// WithResponseModelNames records request-local names for the upstream proxy.
func WithResponseModelNames(r *http.Request, client string, upstream ...string) *http.Request {
	var matches []string
	for _, name := range upstream {
		if name != "" && name != client && !slices.Contains(matches, name) {
			matches = append(matches, name)
		}
	}
	if client == "" || len(matches) == 0 {
		return r
	}
	r = r.Clone(context.WithValue(r.Context(), responseModelKey{}, responseModelNames{client, matches}))
	// Let the Go transport negotiate gzip and transparently decompress it.
	r.Header.Del("Accept-Encoding")
	return r
}

const maxModelJSONBytes = 16 * 1024 * 1024
const maxModelStreamRecordBytes = 4 * 1024 * 1024

// RewriteResponseModelNames updates only known protocol fields on opted-in
// responses. Unknown formats and oversized records pass through.
func RewriteResponseModelNames(resp *http.Response) error {
	if resp.Request == nil || resp.Body == nil || resp.Body == http.NoBody ||
		resp.Request.Method == http.MethodHead || resp.StatusCode == http.StatusPartialContent ||
		resp.StatusCode == http.StatusSwitchingProtocols || resp.ContentLength == 0 {
		return nil
	}
	names, ok := resp.Request.Context().Value(responseModelKey{}).(responseModelNames)
	if !ok {
		return nil
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return nil
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case mediaType == "text/event-stream", mediaType == "application/x-ndjson", mediaType == "application/ndjson":
		resp.Body = &modelResponseStream{body: resp.Body, reader: bufio.NewReader(resp.Body), names: names, sse: mediaType == "text/event-stream"}
		resp.ContentLength = -1
		resp.Header.Del("Content-Length")
		removeBodyValidators(resp.Header)
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		if resp.ContentLength > maxModelJSONBytes {
			return nil
		}
		original := resp.Body
		body, err := io.ReadAll(io.LimitReader(original, maxModelJSONBytes+1))
		if err != nil {
			return err
		}
		if len(body) > maxModelJSONBytes {
			resp.Body = &prefixedResponseBody{Reader: io.MultiReader(bytes.NewReader(body), original), Closer: original}
			return nil
		}
		original.Close()
		updated := names.rewriteJSON(body)
		resp.Body = io.NopCloser(bytes.NewReader(updated))
		if !bytes.Equal(updated, body) {
			resp.ContentLength = int64(len(updated))
			resp.Header.Set("Content-Length", strconv.Itoa(len(updated)))
			removeBodyValidators(resp.Header)
		}
	}
	return nil
}

type prefixedResponseBody struct {
	io.Reader
	io.Closer
}

func removeBodyValidators(header http.Header) {
	for _, key := range []string{"ETag", "Content-MD5", "Digest", "Content-Digest", "Repr-Digest"} {
		header.Del(key)
	}
}

func (names responseModelNames) rewriteJSON(data []byte) []byte {
	if len(bytes.TrimSpace(data)) == 0 || !gjson.ValidBytes(data) {
		return data
	}
	// These are model identifiers in known inference response envelopes, never
	// generated text, arbitrary JSON keys, tool arguments or substring matches.
	paths := []string{"model", "model_name", "model_alias", "response.model", "message.model", "generation_settings.model", "error.model"}
	if gjson.GetBytes(data, "object").Str == "model" {
		paths = append(paths, "id")
	}
	for _, path := range paths {
		value := gjson.GetBytes(data, path)
		if value.Type == gjson.String && slices.Contains(names.upstream, value.Str) {
			if updated, err := sjson.SetBytes(data, path, names.client); err == nil {
				data = updated
			}
		}
	}
	return data
}

type modelResponseStream struct {
	body    io.ReadCloser
	reader  *bufio.Reader
	names   responseModelNames
	sse     bool
	bypass  bool
	partial bool
	pending []byte
	err     error
}

func (s *modelResponseStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(s.pending) == 0 && s.err == nil {
		s.pending, s.err = s.readRecord()
	}
	if len(s.pending) == 0 {
		return 0, s.err
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

func (s *modelResponseStream) Close() error { return s.body.Close() }

func (s *modelResponseStream) readRecord() ([]byte, error) {
	var record []byte
	for {
		part, err := s.reader.ReadSlice('\n')
		complete := err != bufio.ErrBufferFull
		blank := complete && !s.partial && len(bytes.TrimRight(part, "\r\n")) == 0
		s.partial = !complete
		boundary := complete && (!s.sse || blank || err != nil)
		record = append(record, part...)
		if err == bufio.ErrBufferFull {
			err = nil
		}
		if s.bypass || len(record) > maxModelStreamRecordBytes {
			s.bypass = !boundary
			return record, err
		}
		if boundary {
			if s.sse {
				return s.names.rewriteEvent(record), err
			}
			return s.names.rewriteJSON(record), err
		}
		// Flush SSE comments, IDs and event headers immediately when they
		// precede any data. Only data lines need to be buffered together.
		if s.sse && complete && len(record) == len(part) && !bytes.HasPrefix(part, []byte("data:")) {
			return record, err
		}
	}
}

func (names responseModelNames) rewriteEvent(frame []byte) []byte {
	lines := bytes.SplitAfter(frame, []byte("\n"))
	var data [][]byte
	for _, line := range lines {
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			value = bytes.TrimRight(value, "\r\n")
			data = append(data, bytes.TrimPrefix(value, []byte(" ")))
		}
	}
	old := bytes.Join(data, []byte("\n"))
	updated := names.rewriteJSON(old)
	if bytes.Equal(old, updated) {
		return frame
	}
	var result []byte
	written := false
	for _, line := range lines {
		if !bytes.HasPrefix(line, []byte("data:")) {
			result = append(result, line...)
			continue
		}
		if written {
			continue
		}
		written = true
		eol := "\n"
		if bytes.HasSuffix(line, []byte("\r\n")) {
			eol = "\r\n"
		}
		for _, value := range bytes.Split(updated, []byte("\n")) {
			result = append(result, "data: "...)
			result = append(result, value...)
			result = append(result, eol...)
		}
	}
	return result
}
