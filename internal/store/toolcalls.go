package store

import (
	"context"
	"time"
)

// Tool call observations (issue #30). One record is one tool definition a
// client offered to the model (outcome ToolOffered) or one tool call a model
// response emitted (outcome ToolCalled), extracted inline while the request is
// being recorded.

const (
	// ToolCalled marks a tool call observed in a model response.
	ToolCalled = "called"
	// ToolOffered marks a tool definition offered by the client request.
	ToolOffered = "offered"
)

// ToolCallSource values as written to the source column. A qualified tool
// name (mcptools.NameSeparator joins) maps to its provider; the
// mcp__<server>__<tool> convention maps to "mcp:<server>"; anything else is
// ToolSourceLocal.
const (
	ToolSourceLocal = "local"
	ToolSourceMCP   = "mcp"
)

// ToolCallRecord is one offered/called observation for an activity row.
type ToolCallRecord struct {
	// ToolName is the qualified name as seen on the wire, e.g.
	// "mcp__filesystem__read_file", "docs__search" or "get_weather".
	ToolName string
	// Source groups the tool: "mcp:<server>", "<provider>" or "local".
	Source string
	// Target is the file/argument target derived from the call arguments
	// (first of path, filePath, file, ...); "" when the call has none.
	Target string
	// Outcome is ToolCalled or ToolOffered.
	Outcome string
	// CallIndex is the tool call's position in its message, or -1 when
	// unknown (offered definitions).
	CallIndex int
}

// ToolCallQuery filters the aggregate tool queries. The zero time on After or
// Before is unbounded in that direction.
type ToolCallQuery struct {
	// Model filters on the exact model ID; "" matches every model.
	Model  string
	After  time.Time
	Before time.Time
}

// ToolUsage is one aggregated tool row: how often the tool was called by
// model responses and how often clients offered it.
type ToolUsage struct {
	Name    string `json:"name"`
	Source  string `json:"source"`
	Calls   int64  `json:"calls"`
	Offered int64  `json:"offered"`
	// LastTS is the unix second of the newest called observation, 0 when the
	// tool was only ever offered.
	LastTS int64 `json:"last_ts"`
}

// SourceUsage aggregates tool rows per source group.
type SourceUsage struct {
	Source  string `json:"source"`
	Calls   int64  `json:"calls"`
	Offered int64  `json:"offered"`
}

// TargetUsage is one aggregated call target (a file path, typically).
type TargetUsage struct {
	Target string `json:"target"`
	Calls  int64  `json:"calls"`
}

// ToolCallStats is the /api/metrics/tools payload: totals plus ranked lists.
type ToolCallStats struct {
	TotalCalls   int64         `json:"total_calls"`
	TotalOffered int64         `json:"total_offered"`
	ByTool       []ToolUsage   `json:"by_tool"`
	BySource     []SourceUsage `json:"by_source"`
	TopTargets   []TargetUsage `json:"top_targets"`
}

// ToolCallRepository persists and aggregates tool call observations.
//
// Retention is independent of activity pruning: rows live until the table
// reaches its configured row cap (ToolStatsMaxRows), enforced at insert time.
type ToolCallRepository interface {
	// Insert stores the records observed for one activity row and then trims
	// the table to maxRows (a maxRows of zero or less skips trimming). An
	// empty records slice is a no-op. Statistics must never fail a request:
	// callers are expected to log insert failures, not propagate them.
	Insert(ctx context.Context, activityID int, ts time.Time, modelID string, records []ToolCallRecord, maxRows int) error

	// Stats aggregates the matching observations. Each ranked list carries at
	// most limit rows (a limit of zero or less is a no-limit query).
	Stats(ctx context.Context, query ToolCallQuery, limit int) (ToolCallStats, error)

	// Prune deletes all but the newest maxRows rows. A maxRows of zero or
	// less is a no-op.
	Prune(ctx context.Context, maxRows int) error
}
