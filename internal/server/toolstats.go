package server

import (
	"sort"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/mcptools"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/tidwall/gjson"
)

// Tool call extraction (issue #30). Tool identity is already displayed per
// capture in the UI (splitRequestParts); this is the same reading done
// server-side at record time so the observations can be aggregated.
//
// Counting rules that keep the numbers honest:
//   - "called" is taken from the RESPONSE only. A chat request replays the
//     whole conversation, so counting request-side calls would multiply a
//     20-turn agent session by 210.
//   - "offered" is taken from the request's tools[] definitions: one record
//     per distinct name, so a large definition list does not flood the table.
//   - Streaming responses carry the tool name in the first delta for an
//     index and only argument fragments afterwards, so deltas accumulate
//     per index and the arguments are decoded at the end.
//   - Raw Anthropic bodies (passthroughAnthropic models) are not parsed yet.

const (
	// maxToolCallsPerRequest bounds, independently, the offered definitions
	// and the called observations extracted from one request. An agent
	// session with a huge history is read but its results are cut.
	maxToolCallsPerRequest = 64
	// maxToolReqBodyBytes bounds the request re-read when the body was not
	// buffered for captures. Tool definitions live at the top of the JSON;
	// eight megabytes is far past generous for them.
	maxToolReqBodyBytes = 8 << 20
	// maxToolTargetLen caps a derived target string. Arguments are never
	// stored: they can carry file contents or secrets, the derived target
	// cannot.
	maxToolTargetLen = 512
)

// extractToolRecords reads the request and response bodies of a metered
// model-dispatched POST and returns the observations to store. Both bodies
// may be empty or unparseable; the result is simply fewer records.
func extractToolRecords(reqBody, respBody []byte, respContentType string) []store.ToolCallRecord {
	records := make([]store.ToolCallRecord, 0, 8)

	// Offered: every distinct tools[] definition name, once per request.
	// Offered and called carry independent budgets: a client offering 64+
	// tool definitions must not erase the response's call records.
	seen := map[string]bool{}
	offered := 0
	for _, def := range gjson.GetBytes(reqBody, "tools").Array() {
		if offered >= maxToolCallsPerRequest {
			break
		}
		name := def.Get("function.name").String()
		if name == "" {
			name = def.Get("name").String()
		}
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		records = append(records, store.ToolCallRecord{
			ToolName:  name,
			Source:    toolSource(name),
			Outcome:   store.ToolOffered,
			CallIndex: -1,
		})
		offered++
	}

	if len(respBody) == 0 {
		return records
	}

	if strings.Contains(respContentType, "text/event-stream") {
		records = append(records, toolCallsFromSSE(respBody)...)
		return records
	}

	// Non-streaming response: tool calls on the message, plus the legacy
	// bare function_call shape.
	called := 0
	records = append(records, toolCallsFromJSON(gjson.GetBytes(respBody, "choices").Array(), &called)...)
	return records
}

// toolCallsFromJSON reads non-streaming calls from one response's choices,
// stopping once calledCount reaches the per-request budget.
func toolCallsFromJSON(choices []gjson.Result, calledCount *int) []store.ToolCallRecord {
	records := make([]store.ToolCallRecord, 0, 4)
	for _, choice := range choices {
		if *calledCount >= maxToolCallsPerRequest {
			return records
		}
		for _, call := range choice.Get("message.tool_calls").Array() {
			rec := calledRecord(
				call.Get("function.name").String(),
				call.Get("function.arguments").String(),
				int(call.Get("index").Int()),
			)
			if rec != nil {
				records = append(records, *rec)
				*calledCount++
			}
			if *calledCount >= maxToolCallsPerRequest {
				return records
			}
		}
		if fc := choice.Get("message.function_call"); fc.Exists() {
			rec := calledRecord(
				fc.Get("name").String(),
				fc.Get("arguments").String(),
				0,
			)
			if rec != nil {
				records = append(records, *rec)
				*calledCount++
			}
			if *calledCount >= maxToolCallsPerRequest {
				return records
			}
		}
	}
	return records
}

// toolCallsFromSSE walks the stream's data: lines and accumulates streamed
// tool calls per index: the first delta for an index names the tool, later
// deltas append argument fragments.
func toolCallsFromSSE(respBody []byte) []store.ToolCallRecord {
	type pending struct {
		name string
		args strings.Builder
	}
	streams := map[int]*pending{}

	for _, line := range strings.Split(string(respBody), "\n") {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			continue
		}
		if !gjson.Valid(data) {
			continue
		}
		for _, choice := range gjson.Get(data, "choices").Array() {
			for _, call := range choice.Get("delta.tool_calls").Array() {
				index := int(call.Get("index").Int())
				p := streams[index]
				if p == nil {
					if len(streams) >= maxToolCallsPerRequest {
						continue
					}
					p = &pending{}
					streams[index] = p
				}
				if name := strings.TrimSpace(call.Get("function.name").String()); name != "" && p.name == "" {
					p.name = name
				}
				if args := call.Get("function.arguments").String(); args != "" {
					p.args.WriteString(args)
				}
			}
		}
	}

	indexes := make([]int, 0, len(streams))
	for index := range streams {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)

	records := make([]store.ToolCallRecord, 0, len(streams))
	for _, index := range indexes {
		p := streams[index]
		rec := calledRecord(p.name, p.args.String(), index)
		if rec == nil {
			continue
		}
		records = append(records, *rec)
		if len(records) >= maxToolCallsPerRequest {
			break
		}
	}
	return records
}

// calledRecord builds one called observation. A call whose name is empty
// yields nil (a fragment-only stream we never saw named). Two calls to one
// tool in one response are two observations: repetition is real signal.
func calledRecord(name, args string, index int) *store.ToolCallRecord {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	return &store.ToolCallRecord{
		ToolName:  name,
		Source:    toolSource(name),
		Target:    toolTarget(args),
		Outcome:   store.ToolCalled,
		CallIndex: index,
	}
}

// toolSource groups a qualified tool name: mcp__<server>__<tool> is an MCP
// server's tool ("mcp:<server>"); any other <prefix>__<tool> name is grouped
// under <prefix> by the universal __ convention (usually a llama-swap MCP
// provider, but a client-local tool named like that groups the same way);
// anything else is a client-local tool.
func toolSource(name string) string {
	parts := strings.Split(name, mcptools.NameSeparator)
	switch {
	case len(parts) >= 3 && parts[0] == "mcp":
		return store.ToolSourceMCP + ":" + parts[1]
	case len(parts) == 2:
		if _, _, ok := mcptools.SplitName(name); ok {
			return parts[0]
		}
	}
	return store.ToolSourceLocal
}

// toolTarget derives the call's target file/argument from the arguments
// JSON: the first known key that carries a non-empty string (or array
// element) wins. Parse failures and argument-free tools yield "".
func toolTarget(args string) string {
	args = strings.TrimSpace(args)
	if args == "" || !gjson.Valid(args) {
		return ""
	}
	result := gjson.Parse(args)
	for _, key := range []string{"path", "filePath", "file_path", "file", "target_file", "filename", "notebook_path"} {
		if v := result.Get(key); v.Exists() && v.Type == gjson.String {
			return truncateTarget(v.String())
		}
	}
	if paths := result.Get("paths"); paths.IsArray() {
		for _, p := range paths.Array() {
			if p.Type == gjson.String && p.String() != "" {
				return truncateTarget(p.String())
			}
		}
	}
	return ""
}

func truncateTarget(target string) string {
	target = strings.TrimSpace(target)
	if len(target) > maxToolTargetLen {
		return target[:maxToolTargetLen]
	}
	return target
}
