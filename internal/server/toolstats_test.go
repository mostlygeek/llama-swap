package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/store"
)

func TestExtractToolRecords_OfferedAndCalled(t *testing.T) {
	reqBody := []byte(`{
		"model": "m",
		"tools": [
			{"type": "function", "function": {"name": "mcp__filesystem__read_file", "parameters": {}}},
			{"type": "function", "function": {"name": "mcp__filesystem__read_file"}},
			{"type": "function", "function": {"name": "docs__search"}},
			{"type": "function", "name": "get_weather"},
			{"type": "function", "function": {}}
		],
		"messages": [{"role": "user", "content": "hi"}]
	}`)
	respBody := []byte(`{
		"choices": [{
			"message": {
				"role": "assistant",
				"tool_calls": [
					{"index": 0, "function": {"name": "mcp__filesystem__read_file", "arguments": "{\"path\":\"/etc/hosts\"}"}},
					{"index": 1, "function": {"name": "mcp__filesystem__read_file", "arguments": "{\"path\":\"/etc/passwd\"}"}},
					{"index": 2, "function": {"name": "docs__search", "arguments": "{\"query\":\"golang\"}"}}
				]
			}
		}]
	}`)

	records := extractToolRecords(reqBody, respBody, "application/json")

	var offered, called int
	readFileCalls := 0
	for _, r := range records {
		switch r.Outcome {
		case store.ToolOffered:
			offered++
		case store.ToolCalled:
			called++
		}
		if r.ToolName == "mcp__filesystem__read_file" && r.Outcome == store.ToolCalled {
			readFileCalls++
		}
	}
	// Offered dedupes: 3 distinct names survive the 4 name-bearing entries.
	if offered != 3 {
		t.Fatalf("offered = %d, want 3", offered)
	}
	// Two calls to one tool are two observations.
	if called != 3 || readFileCalls != 2 {
		t.Fatalf("called = %d (read_file %d), want 3/2", called, readFileCalls)
	}

	// Source grouping: mcp server, own provider and local.
	want := map[string]string{
		"mcp__filesystem__read_file": "mcp:filesystem",
		"docs__search":               "docs",
		"get_weather":                "local",
	}
	for _, r := range records {
		if want[r.ToolName] != "" && r.Source != want[r.ToolName] {
			t.Fatalf("%s source = %q, want %q", r.ToolName, r.Source, want[r.ToolName])
		}
	}

	// Targets derived from arguments.
	targets := map[string]int{}
	for _, r := range records {
		if r.Outcome == store.ToolCalled {
			targets[r.Target]++
		}
	}
	if targets["/etc/hosts"] != 1 || targets["/etc/passwd"] != 1 {
		t.Fatalf("targets = %v", targets)
	}
}

func TestExtractToolRecords_LegacyFunctionCall(t *testing.T) {
	respBody := []byte(`{
		"choices": [{"message": {"role": "assistant", "function_call": {"name": "read_file", "arguments": "{\"file\":\"/tmp/x\"}"}}}]
	}`)
	records := extractToolRecords(nil, respBody, "application/json")
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	r := records[0]
	if r.ToolName != "read_file" || r.Source != "local" || r.Target != "/tmp/x" || r.Outcome != store.ToolCalled {
		t.Fatalf("record = %+v", r)
	}
}

func TestExtractToolRecords_StreamedCallsAccumulatePerIndex(t *testing.T) {
	respBody := strings.Join([]string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"mcp__filesystem__read_file","arguments":""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"/etc/hosts\"}"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"name":"glob","arguments":"{\"pattern\":\"*.go\"}"}}]}}]}`,
		`data: [DONE]`,
		"",
	}, "\n")

	records := extractToolRecords(nil, []byte(respBody), "text/event-stream")
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2", len(records))
	}
	if records[0].ToolName != "mcp__filesystem__read_file" || records[0].Target != "/etc/hosts" || records[0].CallIndex != 0 {
		t.Fatalf("records[0] = %+v", records[0])
	}
	if records[1].ToolName != "glob" || records[1].Target != "" || records[1].CallIndex != 1 {
		t.Fatalf("records[1] = %+v", records[1])
	}
	for _, r := range records {
		if r.Outcome != store.ToolCalled {
			t.Fatalf("record outcome = %+v", r)
		}
		if r.ToolName == "mcp__filesystem__read_file" && r.Source != "mcp:filesystem" {
			t.Fatalf("record source = %+v", r)
		}
	}
}

func TestExtractToolRecords_EmptyAndGarbageAreTolerated(t *testing.T) {
	records := extractToolRecords(nil, nil, "application/json")
	if len(records) != 0 {
		t.Fatalf("records = %d, want 0", len(records))
	}
	records = extractToolRecords([]byte("not json"), []byte("also not"), "text/html")
	if len(records) != 0 {
		t.Fatalf("garbage records = %d, want 0", len(records))
	}
	// A streamed call whose name never arrives yields nothing.
	resp := strings.Join([]string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":1}"}}]}}]}`,
		`data: [DONE]`,
		"",
	}, "\n")
	records = extractToolRecords(nil, []byte(resp), "text/event-stream")
	if len(records) != 0 {
		t.Fatalf("nameless stream records = %d, want 0", len(records))
	}
}

func TestExtractToolRecords_TargetKeysAndCap(t *testing.T) {
	// Each known key resolves in priority order.
	for key, want := range map[string]string{
		"path":          "/a",
		"filePath":      "/b",
		"file_path":     "/c",
		"file":          "/d",
		"target_file":   "/e",
		"filename":      "/f",
		"notebook_path": "/g",
	} {
		args := `{\"` + key + `\":\"` + want + `\"}`
		args = strings.ReplaceAll(args, `\"`, `"`)
		records := extractToolRecords(nil, []byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"t","arguments":`+quoteJSON(args)+`}}]}}]}`), "application/json")
		if len(records) != 1 || records[0].Target != want {
			t.Fatalf("key %s: records = %+v", key, records)
		}
	}

	// paths[] falls back to its first string element.
	args := `{"paths":["/p/one","/p/two"]}`
	records := extractToolRecords(nil, []byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"t","arguments":`+quoteJSON(args)+`}}]}}]}`), "application/json")
	if len(records) != 1 || records[0].Target != "/p/one" {
		t.Fatalf("paths[] records = %+v", records)
	}

	// A target longer than the cap is truncated; raw arguments are never kept.
	long := "/" + strings.Repeat("x", maxToolTargetLen+50)
	args = `{"path":"` + long + `"}`
	records = extractToolRecords(nil, []byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"t","arguments":`+quoteJSON(args)+`}}]}}]}`), "application/json")
	if len(records) != 1 || len(records[0].Target) != maxToolTargetLen {
		t.Fatalf("long target record = %+v", records[0])
	}
	if strings.Contains(records[0].Target, "xxxxx\"}") {
		t.Fatalf("target carries raw argument tail: %q", records[0].Target[len(records[0].Target)-20:])
	}

	// Non-string scalar targets are ignored.
	args = `{"path":42}`
	records = extractToolRecords(nil, []byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"t","arguments":`+quoteJSON(args)+`}}]}}]}`), "application/json")
	if len(records) != 1 || records[0].Target != "" {
		t.Fatalf("numeric target records = %+v", records)
	}
}

func TestExtractToolRecords_OfferedCap(t *testing.T) {
	var defs []string
	for i := 0; i < maxToolCallsPerRequest+10; i++ {
		defs = append(defs, `{"type":"function","function":{"name":"tool_`+strconv.Itoa(i)+`"}}`)
	}
	reqBody := []byte(`{"tools":[` + strings.Join(defs, ",") + `]}`)
	records := extractToolRecords(reqBody, nil, "application/json")
	if len(records) != maxToolCallsPerRequest {
		t.Fatalf("records = %d, want %d", len(records), maxToolCallsPerRequest)
	}
}

// quoteJSON embeds args as a JSON string literal.
func quoteJSON(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func TestServer_ToolCallsRecordedFromMeteredChat(t *testing.T) {
	respBody := `{"choices":[{"message":{"role":"assistant","tool_calls":[{"index":0,"function":{"name":"mcp__fs__read_file","arguments":"{\"path\":\"/etc/hosts\"}"}}]}}]}`
	local := newStubRouter([]string{"m"}, "ok")
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}
	s := newTestServer(local, newStubRouter(nil, ""))

	reqBody := `{"model":"m","tools":[{"type":"function","function":{"name":"mcp__fs__read_file"}},{"type":"function","function":{"name":"glob"}}],"messages":[]}`
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	r.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	stats, err := s.store.ToolCalls().Stats(context.Background(), store.ToolCallQuery{}, 10)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.TotalOffered != 2 {
		t.Fatalf("offered = %d, want 2", stats.TotalOffered)
	}
	if stats.TotalCalls != 1 {
		t.Fatalf("called = %d, want 1", stats.TotalCalls)
	}
	if len(stats.TopTargets) != 1 || stats.TopTargets[0].Target != "/etc/hosts" {
		t.Fatalf("top_targets = %+v", stats.TopTargets)
	}
	if len(stats.ByTool) == 0 || stats.ByTool[0].Name != "mcp__fs__read_file" || stats.ByTool[0].Source != "mcp:fs" {
		t.Fatalf("by_tool = %+v", stats.ByTool)
	}
}

func TestExtractToolRecords_OfferedCapLeavesRoomForCalled(t *testing.T) {
	// A client offering more than the per-request budget of definitions must
	// not erase the response's call records (issue #30's headline metric).
	var defs []string
	for i := 0; i < maxToolCallsPerRequest+10; i++ {
		defs = append(defs, `{"type":"function","function":{"name":"tool_`+strconv.Itoa(i)+`"}}`)
	}
	reqBody := []byte(`{"tools":[` + strings.Join(defs, ",") + `]}`)
	respBody := []byte(`{"choices":[{"message":{"tool_calls":[{"index":0,"function":{"name":"mcp__fs__read_file","arguments":"{\"path\":\"/x\"}"}}]}}]}`)

	records := extractToolRecords(reqBody, respBody, "application/json")
	offered, called := 0, 0
	for _, r := range records {
		if r.Outcome == store.ToolOffered {
			offered++
		}
		if r.Outcome == store.ToolCalled {
			called++
		}
	}
	if offered != maxToolCallsPerRequest {
		t.Fatalf("offered = %d, want %d", offered, maxToolCallsPerRequest)
	}
	if called != 1 {
		t.Fatalf("called = %d, want 1 (independent budget)", called)
	}
}
