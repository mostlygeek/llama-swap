package swaputil

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestRewriteResponseModelNames(t *testing.T) {
	for _, tc := range []struct {
		name, media, input, want string
	}{
		{"JSON identifiers only", "application/json", `{"model":"apple","content":"apple","message":{"model":"apple","content":"apple"},"arguments":{"model":"apple"},"model_name":"apple-pie","nested":{"id":"apple"}}`,
			`{"model":"pear","content":"apple","message":{"model":"pear","content":"apple"},"arguments":{"model":"apple"},"model_name":"apple-pie","nested":{"id":"apple"}}`},
		{"model descriptor", "application/json", `{"object":"model","id":"apple","root":"apple-pie"}`, `{"object":"model","id":"pear","root":"apple-pie"}`},
		{"non-model ID", "application/json", `{"object":"chat.completion","id":"apple","model":"apple-pie"}`, `{"object":"chat.completion","id":"apple","model":"apple-pie"}`},
		{"binary", "application/octet-stream", `{"model":"apple"}`, `{"model":"apple"}`},
		{"SSE", "text/event-stream", ": apple\r\n\r\nevent: apple\r\ndata: {\"response\":\r\ndata: {\"model\":\"apple\",\"text\":\"apple\"}}\r\n\r\ndata: [DONE]\r\n\r\n",
			": apple\r\n\r\nevent: apple\r\ndata: {\"response\":\r\ndata: {\"model\":\"pear\",\"text\":\"apple\"}}\r\n\r\ndata: [DONE]\r\n\r\n"},
		{"NDJSON", "application/x-ndjson", "{\"model\":\"apple\",\"response\":\"apple\"}\n{\"model\":\"apple-pie\"}\n",
			"{\"model\":\"pear\",\"response\":\"apple\"}\n{\"model\":\"apple-pie\"}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := WithResponseModelNames(httptest.NewRequest("GET", "/", nil), "pear", "apple")
			resp := &http.Response{
				Request: r, Body: io.NopCloser(strings.NewReader(tc.input)), ContentLength: int64(len(tc.input)),
				Header: http.Header{"Content-Type": {tc.media}, "Content-Length": {strconv.Itoa(len(tc.input))}},
			}
			if err := RewriteResponseModelNames(resp); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || string(got) != tc.want {
				t.Fatalf("body = %q, want %q, err = %v", got, tc.want, err)
			}
			if resp.ContentLength >= 0 && resp.ContentLength != int64(len(got)) {
				t.Fatalf("wrong length %d for body with %d bytes", resp.ContentLength, len(got))
			}
		})
	}
}

func TestRewriteResponseModelNames_OversizedSSERecordResumes(t *testing.T) {
	first := "data: {\"model\":\"apple\",\"content\":\"" + strings.Repeat("x", maxModelStreamRecordBytes) + "\"}\n\n"
	next := "data: {\"model\":\"apple\"}\n\n"
	stream := first + next
	resp := &http.Response{
		Request: WithResponseModelNames(httptest.NewRequest("GET", "/", nil), "pear", "apple"),
		Body:    io.NopCloser(strings.NewReader(stream)),
		Header:  http.Header{"Content-Type": {"text/event-stream"}}, ContentLength: -1,
	}
	if err := RewriteResponseModelNames(resp); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil || len(got) != len(stream)-1 || !strings.HasPrefix(string(got), first) ||
		!strings.HasSuffix(string(got), "data: {\"model\":\"pear\"}\n\n") {
		t.Fatalf("oversized first event was changed or next event was not rewritten, err = %v", err)
	}
}
