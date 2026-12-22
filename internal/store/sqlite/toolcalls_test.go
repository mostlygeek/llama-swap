package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

func TestStore_ToolCalls_InsertAndStats(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rc := st.ToolCalls()

	ts := time.Unix(7200, 0)
	err = rc.Insert(ctx, 1, ts, "m1", []store.ToolCallRecord{
		{ToolName: "mcp__filesystem__read_file", Source: "mcp:filesystem", Target: "/etc/hosts", Outcome: store.ToolCalled, CallIndex: 0},
		{ToolName: "mcp__filesystem__read_file", Source: "mcp:filesystem", Target: "/etc/passwd", Outcome: store.ToolCalled, CallIndex: 1},
		{ToolName: "docs__search", Source: "docs", Outcome: store.ToolCalled, CallIndex: 2},
		{ToolName: "get_weather", Source: store.ToolSourceLocal, Outcome: store.ToolCalled, CallIndex: 3},
		{ToolName: "mcp__filesystem__write_file", Source: "mcp:filesystem", Outcome: store.ToolOffered, CallIndex: -1},
		{ToolName: "glob", Source: store.ToolSourceLocal, Outcome: store.ToolOffered, CallIndex: -1},
	}, 0)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}

	stats, err := rc.Stats(ctx, store.ToolCallQuery{}, 10)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.TotalCalls != 4 || stats.TotalOffered != 2 {
		t.Fatalf("totals = called %d offered %d, want 4/2", stats.TotalCalls, stats.TotalOffered)
	}

	// by_tool: ranked by calls then offered then name.
	if len(stats.ByTool) != 5 {
		t.Fatalf("by_tool len = %d, want 5", len(stats.ByTool))
	}
	top := stats.ByTool[0]
	if top.Name != "mcp__filesystem__read_file" || top.Source != "mcp:filesystem" || top.Calls != 2 || top.Offered != 0 || top.LastTS != ts.Unix() {
		t.Fatalf("top tool = %+v", top)
	}
	for _, u := range stats.ByTool {
		if u.Name == "glob" && (u.Calls != 0 || u.Offered != 1 || u.LastTS != 0) {
			t.Fatalf("offered-only tool row = %+v", u)
		}
	}

	// by_source: mcp:filesystem leads with 2 calls.
	if len(stats.BySource) == 0 || stats.BySource[0].Source != "mcp:filesystem" || stats.BySource[0].Calls != 2 {
		t.Fatalf("by_source[0] = %+v", stats.BySource[0])
	}

	// top_targets only counts called rows with a target.
	if len(stats.TopTargets) != 2 {
		t.Fatalf("top_targets len = %d, want 2", len(stats.TopTargets))
	}
	if stats.TopTargets[0].Target != "/etc/hosts" || stats.TopTargets[0].Calls != 1 {
		t.Fatalf("top_targets[0] = %+v", stats.TopTargets[0])
	}

	// Model filter.
	stats, err = rc.Stats(ctx, store.ToolCallQuery{Model: "m1"}, 0)
	if err != nil {
		t.Fatalf("Stats model filter: %v", err)
	}
	if stats.TotalCalls != 4 {
		t.Fatalf("model filter totals = %d, want 4", stats.TotalCalls)
	}
	stats, err = rc.Stats(ctx, store.ToolCallQuery{Model: "other"}, 0)
	if err != nil {
		t.Fatalf("Stats model filter 2: %v", err)
	}
	if stats.TotalCalls != 0 {
		t.Fatalf("unknown model filter totals = %d, want 0", stats.TotalCalls)
	}

	// Time window filters.
	stats, err = rc.Stats(ctx, store.ToolCallQuery{After: ts.Add(time.Minute)}, 0)
	if err != nil {
		t.Fatalf("Stats after filter: %v", err)
	}
	if stats.TotalCalls != 0 {
		t.Fatalf("after filter totals = %d, want 0", stats.TotalCalls)
	}
	stats, err = rc.Stats(ctx, store.ToolCallQuery{Before: ts.Add(time.Minute)}, 0)
	if err != nil {
		t.Fatalf("Stats before filter: %v", err)
	}
	if stats.TotalCalls != 4 {
		t.Fatalf("before filter totals = %d, want 4", stats.TotalCalls)
	}

	// Limit bounds the ranked lists but not the totals.
	stats, err = rc.Stats(ctx, store.ToolCallQuery{}, 2)
	if err != nil {
		t.Fatalf("Stats limit: %v", err)
	}
	if len(stats.ByTool) != 2 || len(stats.TopTargets) != 2 {
		t.Fatalf("limited lists = %d/%d, want 2/2", len(stats.ByTool), len(stats.TopTargets))
	}
	if stats.TotalCalls != 4 {
		t.Fatalf("limited totals = %d, want 4", stats.TotalCalls)
	}

	// An empty insert is a no-op, not an error.
	if err := rc.Insert(ctx, 2, ts, "m1", nil, 0); err != nil {
		t.Fatalf("empty insert: %v", err)
	}
}

func TestStore_ToolCalls_PruneKeepsNewest(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rc := st.ToolCalls()

	for i := 0; i < 5; i++ {
		if err := rc.Insert(ctx, i+1, time.Unix(int64(100+i), 0), "m", []store.ToolCallRecord{
			{ToolName: "tool", Source: store.ToolSourceLocal, Outcome: store.ToolCalled},
		}, 0); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := rc.Prune(ctx, 3); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	stats, err := rc.Stats(ctx, store.ToolCallQuery{}, 0)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.TotalCalls != 3 {
		t.Fatalf("after prune total = %d, want 3", stats.TotalCalls)
	}
	// The newest rows (activity ids 3,4,5) survive.
	if len(stats.ByTool) != 1 || stats.ByTool[0].Calls != 3 {
		t.Fatalf("by_tool after prune = %+v", stats.ByTool)
	}

	// Pruning to a larger cap is a no-op, and so is a non-positive cap.
	if err := rc.Prune(ctx, 100); err != nil {
		t.Fatalf("Prune larger: %v", err)
	}
	if err := rc.Prune(ctx, 0); err != nil {
		t.Fatalf("Prune zero: %v", err)
	}
	stats, _ = rc.Stats(ctx, store.ToolCallQuery{}, 0)
	if stats.TotalCalls != 3 {
		t.Fatalf("no-op prune changed totals to %d", stats.TotalCalls)
	}
}

func TestStore_ToolCalls_InsertPrunesAtCap(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rc := st.ToolCalls()

	// The insert-time cap keeps the table bounded without a separate Prune
	// call (issue #30 independent retention).
	for i := 0; i < 6; i++ {
		if err := rc.Insert(ctx, i+1, time.Unix(int64(100+i), 0), "m", []store.ToolCallRecord{
			{ToolName: "tool", Source: store.ToolSourceLocal, Outcome: store.ToolCalled},
		}, 4); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	stats, err := rc.Stats(ctx, store.ToolCallQuery{}, 0)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.TotalCalls != 4 {
		t.Fatalf("capped total = %d, want 4", stats.TotalCalls)
	}
}
