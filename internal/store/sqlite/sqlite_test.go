package sqlite

import (
	"context"
	"math"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

func TestStore_ActivityOverview(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rows := []struct {
		at                                        int64
		model, peer                               string
		status, in, out, cached, promptMs, decode int
	}{
		{3599, "a", "", 200, 900, 12, 0, -1, -1},
		{3600, "a", "", 200, 100, 30, 40, 1500, 3000},
		{3800, "org/b", "other/host", 500, -1, -1, -1, -1, -1},
		{4000, "org/b", "", 200, 500, 30, 0, -1, -1},
		{10801, "other/host/org/b", "other/host", 200, 60, 10, 20, 1000, -1},
		{10802, "a", "", 200, 900, 12, 0, -1, -1},
	}
	for _, row := range rows {
		_, err := st.Activity().Insert(ctx, store.ActivityLogEntry{
			Timestamp: time.Unix(row.at, 0), Model: row.model, PeerID: row.peer, RespStatusCode: row.status,
			Tokens: store.TokenMetrics{
				InputTokens: row.in, OutputTokens: row.out, CachedTokens: row.cached,
				PromptMs: row.promptMs, DecodeMs: row.decode,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	overview, err := st.Activity().Overview(ctx, store.ActivityFilter{
		Start: time.Unix(3600, 0), End: time.Unix(10801, 0), ModelScope: []string{"a", "other/host/org/b"},
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.ActivityUsageBucket{
		{Start: 3600, ActivityUsage: store.ActivityUsage{Requests: 2, HTTPError: 1, InputTokens: 100, OutputTokens: 30, CacheTokens: 40, TimedInputTokens: 60, TimedOutputTokens: 30, PromptMs: 1500, DecodeMs: 3000}},
		{Start: 7200},
		{Start: 10800, ActivityUsage: store.ActivityUsage{Requests: 1, InputTokens: 60, OutputTokens: 10, CacheTokens: 20, TimedInputTokens: 40, PromptMs: 1000}},
	}
	if !slices.Equal(overview.Buckets, want) {
		t.Fatalf("buckets = %+v, want %+v", overview.Buckets, want)
	}
	if !slices.Equal(overview.RecordedModels, []store.RecordedActivityModel{{ID: "a"}, {ID: "org/b"}, {ID: "other/host/org/b", PeerID: "other/host"}}) {
		t.Fatalf("recorded models = %v", overview.RecordedModels)
	}
	if len(overview.Models) != 2 || overview.Models[1].Model != "other/host/org/b" || overview.Models[1].Requests != 2 {
		t.Fatalf("model totals = %+v", overview.Models)
	}
	page, err := st.Activity().List(ctx, store.ActivityQuery{
		ActivityFilter: store.ActivityFilter{ModelScope: []string{"other/host/org/b"}},
	})
	if err != nil || page.Total != 2 {
		t.Fatalf("peer model page = %+v, err = %v", page, err)
	}

	hourly, err := st.Activity().Overview(ctx, store.ActivityFilter{
		Start: time.Unix(3600, 0), End: time.Unix(10801, 0), ModelScope: []string{"a", "other/host/org/b"},
	}, 3*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hourly.HourlyTokens, want) {
		t.Fatalf("heatmap buckets = %+v, want %+v", hourly.HourlyTokens, want)
	}
	if len(hourly.Buckets) != 2 || hourly.Buckets[0].ActivityUsage != want[0].ActivityUsage ||
		hourly.Buckets[1].ActivityUsage != want[2].ActivityUsage {
		t.Fatalf("rolled-up buckets = %+v", hourly.Buckets)
	}
}

// TestStore_ActivityOverviewBusyTime checks that overview buckets expose
// summed per-row processing time so the UI can divide token counts by busy
// time instead of bucket wall-clock time (issue #1478). Rows report their
// phase durations directly, or imply them from their own rates, or fall
// back to the request duration.
func TestStore_ActivityOverviewBusyTime(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rows := []struct {
		at                               int64
		in, cached, out                  int
		promptMs, decodeMs, durationMs   int
		promptPerSecond, tokensPerSecond float64
	}{
		// Reports both phase durations directly.
		{3600, 2000, 500, 250, 1000, 5000, 6000, 0, 0},
		// Reports no durations but reports both rates: 800 uncached at
		// 800 tok/s prefill implies 1s, 150 output at 64 tok/s implies 2343.75 ms.
		{3660, 1500, 700, 150, -1, -1, 6200, 800, 64},
		// Reports neither: duration_ms is the busy-time fallback for both.
		{3720, 100, 0, 60, -1, -1, 2000, 0, 0},
		// Counts without timing remain in Totals and cannot contribute to a rate.
		{3720, 10, -1, 5, -1, -1, 0, 0, 0},
		{3720, -1, -1, -1, -1, -1, 2000, 0, 0},
	}
	for _, row := range rows {
		_, err := st.Activity().Insert(ctx, store.ActivityLogEntry{
			Timestamp: time.Unix(row.at, 0), Model: "a", DurationMs: row.durationMs,
			Tokens: store.TokenMetrics{
				InputTokens: row.in, CachedTokens: row.cached, OutputTokens: row.out,
				PromptMs: row.promptMs, DecodeMs: row.decodeMs,
				PromptPerSecond: row.promptPerSecond, TokensPerSecond: row.tokensPerSecond,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	overview, err := st.Activity().Overview(ctx, store.ActivityFilter{
		Start: time.Unix(3600, 0), End: time.Unix(3721, 0),
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bucket := overview.Buckets[0]
	if bucket.InputTokens != 3610 || bucket.OutputTokens != 465 || bucket.CacheTokens != 1200 {
		t.Fatalf("unexpected token totals: %+v", bucket)
	}
	if bucket.TimedInputTokens != 2400 || bucket.TimedOutputTokens != 460 {
		t.Fatalf("unexpected timed token totals: %+v", bucket)
	}
	if bucket.PromptMs != 4000 {
		t.Fatalf("prefill busy time = %v ms, want 4000", bucket.PromptMs)
	}
	if bucket.DecodeMs != 9343.75 {
		t.Fatalf("decode busy time = %v ms, want 9343.75", bucket.DecodeMs)
	}
}

func TestStore_ActivityGraphTimeZone(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for _, tc := range []struct {
		name, zone string
		midnight   time.Time
		dayHours   int
	}{
		{"fractional offset", "Asia/Kathmandu", time.Date(2026, 6, 1, 18, 15, 0, 0, time.UTC), 24},
		{"spring forward", "America/New_York", time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC), 23},
		{"fall back", "America/New_York", time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC), 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zone, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			next := tc.midnight.Add(time.Duration(tc.dayHours) * time.Hour)
			filter := store.ActivityFilter{Start: tc.midnight.Add(-time.Minute), End: next, BucketZone: zone}
			for _, timestamp := range []time.Time{tc.midnight.Add(-time.Second), tc.midnight, next.Add(-time.Second), next} {
				_, err := st.Activity().Insert(ctx, store.ActivityLogEntry{
					Timestamp: timestamp, Model: "a", DurationMs: 10,
					Tokens: store.TokenMetrics{InputTokens: 1},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			overview, err := st.Activity().Overview(ctx, filter, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if len(overview.Buckets) != 3 || overview.Buckets[1].Start != tc.midnight.Unix() ||
				overview.Buckets[2].Start != next.Unix() || overview.Buckets[0].Requests != 1 ||
				overview.Buckets[1].Requests != 2 || overview.Buckets[2].Requests != 1 {
				t.Fatalf("unexpected daily usage: %+v", overview.Buckets)
			}
			if len(overview.HourlyTokens) != tc.dayHours+2 {
				t.Fatalf("got %d hourly buckets, want %d", len(overview.HourlyTokens), tc.dayHours+2)
			}
			for i, bucket := range overview.HourlyTokens {
				want := tc.midnight.Add(time.Duration(i-1) * time.Hour).Unix()
				if bucket.Start != want {
					t.Fatalf("hour %d starts at %d, want %d", i, bucket.Start, want)
				}
			}
			diagnostics, err := st.Activity().Diagnostics(ctx, filter, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if len(diagnostics.Buckets) != 3 || diagnostics.Buckets[1].Start != tc.midnight.Unix() ||
				diagnostics.Buckets[1].Latency == nil || diagnostics.Buckets[1].Latency.Samples != 2 {
				t.Fatalf("unexpected daily diagnostics: %+v", diagnostics.Buckets)
			}
		})
	}
}

func TestStore_InsertListAndFilterActivity(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer st.Close()

	for i, model := range []string{"m1", "m2", "m1"} {
		_, err := st.Activity().Insert(ctx, store.ActivityLogEntry{
			Timestamp: time.Unix(int64(100+i), 0),
			Model:     model,
			ReqPath:   "/v1/chat/completions",
			Tokens: store.TokenMetrics{
				InputTokens:     i + 1,
				OutputTokens:    i + 2,
				PromptPerSecond: float64(10 + i),
				TokensPerSecond: float64(20 + i),
			},
			Metadata: map[string]string{"trace": model},
		})
		if err != nil {
			t.Fatalf("InsertActivity: %v", err)
		}
	}

	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 2, Page: 1})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if page.Total != 3 || page.TotalPages != 2 || len(page.Data) != 2 {
		t.Fatalf("page = %+v", page)
	}
	if page.Data[0].ID <= page.Data[1].ID {
		t.Fatalf("activity is not newest first: %+v", page.Data)
	}
	if page.Data[0].Metadata["trace"] != "m1" {
		t.Fatalf("metadata = %+v", page.Data[0].Metadata)
	}

	filtered, err := st.Activity().List(ctx, store.ActivityQuery{
		ActivityFilter: store.ActivityFilter{Models: []string{"m1"}},
		Limit:          10,
		Page:           1,
	})
	if err != nil {
		t.Fatalf("ListActivity filtered: %v", err)
	}
	if filtered.Total != 2 || len(filtered.Data) != 2 {
		t.Fatalf("filtered page = %+v", filtered)
	}
	for _, entry := range filtered.Data {
		if entry.Model != "m1" {
			t.Fatalf("filtered model = %q", entry.Model)
		}
	}
}

// seedFilterActivity inserts 5 rows with ids 1..5 at ts_created 1000..1004,
// alternating models m1/m2/m1/m2/m1, and returns the store.
func seedFilterActivity(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	for i, model := range []string{"m1", "m2", "m1", "m2", "m1"} {
		if _, err := st.Activity().Insert(ctx, store.ActivityLogEntry{
			Timestamp: time.Unix(int64(1000+i), 0),
			Model:     model,
		}); err != nil {
			t.Fatalf("InsertActivity: %v", err)
		}
	}
	return st, ctx
}

// entryIDs returns the ids of a page in the order they were returned.
func entryIDs(entries []store.ActivityLogEntry) []int {
	ids := make([]int, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ID
	}
	return ids
}

func equalIDs(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestStore_ListActivityFilterTimeRange(t *testing.T) {
	st, ctx := seedFilterActivity(t)

	tests := []struct {
		name   string
		filter store.ActivityFilter
		want   []int
	}{
		{"start only", store.ActivityFilter{Start: time.Unix(1002, 0)}, []int{5, 4, 3}},
		{"end only", store.ActivityFilter{End: time.Unix(1001, 0)}, []int{2, 1}},
		{"both bounds inclusive", store.ActivityFilter{Start: time.Unix(1001, 0), End: time.Unix(1003, 0)}, []int{4, 3, 2}},
		{"empty range", store.ActivityFilter{Start: time.Unix(9000, 0)}, []int{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := st.Activity().List(ctx, store.ActivityQuery{ActivityFilter: tt.filter, Limit: 10, Page: 1})
			if err != nil {
				t.Fatalf("ListActivity: %v", err)
			}
			if got := entryIDs(page.Data); !equalIDs(got, tt.want) {
				t.Fatalf("ids = %v, want %v", got, tt.want)
			}
			if page.Total != len(tt.want) {
				t.Fatalf("Total = %d, want %d", page.Total, len(tt.want))
			}
		})
	}
}

func TestStore_ListActivityFilterIDRange(t *testing.T) {
	st, ctx := seedFilterActivity(t)

	tests := []struct {
		name   string
		filter store.ActivityFilter
		want   []int
	}{
		{"min only", store.ActivityFilter{MinID: 4}, []int{5, 4}},
		{"max only", store.ActivityFilter{MaxID: 2}, []int{2, 1}},
		{"both bounds inclusive", store.ActivityFilter{MinID: 2, MaxID: 4}, []int{4, 3, 2}},
		{"single row", store.ActivityFilter{MinID: 3, MaxID: 3}, []int{3}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := st.Activity().List(ctx, store.ActivityQuery{ActivityFilter: tt.filter, Limit: 10, Page: 1})
			if err != nil {
				t.Fatalf("ListActivity: %v", err)
			}
			if got := entryIDs(page.Data); !equalIDs(got, tt.want) {
				t.Fatalf("ids = %v, want %v", got, tt.want)
			}
			if page.Total != len(tt.want) {
				t.Fatalf("Total = %d, want %d", page.Total, len(tt.want))
			}
		})
	}
}

func TestStore_ListActivityFilterModels(t *testing.T) {
	st, ctx := seedFilterActivity(t)

	tests := []struct {
		name   string
		models []string
		want   []int
	}{
		{"single", []string{"m1"}, []int{5, 3, 1}},
		{"multiple", []string{"m1", "m2"}, []int{5, 4, 3, 2, 1}},
		{"blank entries ignored", []string{"m2", "  "}, []int{4, 2}},
		{"all blank matches everything", []string{"", " "}, []int{5, 4, 3, 2, 1}},
		{"unknown model", []string{"nope"}, []int{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := st.Activity().List(ctx, store.ActivityQuery{
				ActivityFilter: store.ActivityFilter{Models: tt.models},
				Limit:          10,
				Page:           1,
			})
			if err != nil {
				t.Fatalf("ListActivity: %v", err)
			}
			if got := entryIDs(page.Data); !equalIDs(got, tt.want) {
				t.Fatalf("ids = %v, want %v", got, tt.want)
			}
		})
	}
}

// Combined filters must AND together, and Total/TotalPages must describe the
// filtered set rather than the whole table.
func TestStore_ListActivityFilterCombinedPaging(t *testing.T) {
	st, ctx := seedFilterActivity(t)

	page, err := st.Activity().List(ctx, store.ActivityQuery{
		ActivityFilter: store.ActivityFilter{
			Models: []string{"m1"},
			Start:  time.Unix(1001, 0),
			MinID:  2,
			MaxID:  5,
		},
		Limit: 1,
		Page:  1,
	})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	// m1 rows are ids 1,3,5; the time and id bounds each drop id 1, leaving
	// 3 and 5.
	if page.Total != 2 || page.TotalPages != 2 {
		t.Fatalf("Total = %d, TotalPages = %d, want 2 and 2", page.Total, page.TotalPages)
	}
	if got := entryIDs(page.Data); !equalIDs(got, []int{5}) {
		t.Fatalf("page 1 ids = %v, want [5]", got)
	}
}

func TestStore_ListActivitySort(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer st.Close()

	// Insert rows whose output_tokens ordering differs from insertion (id) order.
	outputs := []int{30, 10, 20}
	for i, out := range outputs {
		if _, err := st.Activity().Insert(ctx, store.ActivityLogEntry{
			Timestamp: time.Unix(int64(100+i), 0),
			Model:     "m1",
			Tokens:    store.TokenMetrics{OutputTokens: out},
		}); err != nil {
			t.Fatalf("InsertActivity: %v", err)
		}
	}

	asc, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "generated", Order: "asc"})
	if err != nil {
		t.Fatalf("ListActivity asc: %v", err)
	}
	gotAsc := []int{}
	for _, e := range asc.Data {
		gotAsc = append(gotAsc, e.Tokens.OutputTokens)
	}
	if len(gotAsc) != 3 || gotAsc[0] != 10 || gotAsc[1] != 20 || gotAsc[2] != 30 {
		t.Fatalf("ascending generated sort = %v", gotAsc)
	}

	desc, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "generated", Order: "desc"})
	if err != nil {
		t.Fatalf("ListActivity desc: %v", err)
	}
	gotDesc := []int{}
	for _, e := range desc.Data {
		gotDesc = append(gotDesc, e.Tokens.OutputTokens)
	}
	if len(gotDesc) != 3 || gotDesc[0] != 30 || gotDesc[1] != 20 || gotDesc[2] != 10 {
		t.Fatalf("descending generated sort = %v", gotDesc)
	}

	// Unknown sort keys fall back to id ordering (newest first).
	fallback, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "bogus"})
	if err != nil {
		t.Fatalf("ListActivity fallback: %v", err)
	}
	if fallback.Data[0].ID <= fallback.Data[len(fallback.Data)-1].ID {
		t.Fatalf("fallback sort is not newest first: %+v", fallback.Data)
	}
}

func TestStore_ActivityStats(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer st.Close()

	entries := []store.ActivityLogEntry{
		{
			Timestamp: time.Unix(1, 0),
			Model:     "m1",
			Tokens: store.TokenMetrics{
				CachedTokens:    2,
				InputTokens:     10,
				OutputTokens:    20,
				PromptPerSecond: 100,
				TokensPerSecond: 50,
			},
		},
		{
			Timestamp: time.Unix(2, 0),
			Model:     "m1",
			Tokens: store.TokenMetrics{
				CachedTokens:    -1,
				InputTokens:     5,
				OutputTokens:    8,
				PromptPerSecond: 200,
				TokensPerSecond: 100,
			},
		},
		{
			Timestamp: time.Unix(3, 0),
			Model:     "m2",
			Tokens: store.TokenMetrics{
				InputTokens:     7,
				OutputTokens:    9,
				PromptPerSecond: 300,
			},
		},
	}
	for _, entry := range entries {
		if _, err := st.Activity().Insert(ctx, entry); err != nil {
			t.Fatalf("InsertActivity: %v", err)
		}
	}

	stats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{Model: "m1"})
	if err != nil {
		t.Fatalf("ActivityStats: %v", err)
	}
	if stats.TotalRequests != 2 || stats.TotalInputTokens != 15 || stats.TotalOutputTokens != 28 || stats.TotalCacheTokens != 2 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.PromptHistogram == nil || stats.GenerationHistogram == nil {
		t.Fatalf("expected histograms: %+v", stats)
	}
}

// TestStore_PeerActivityEitherName checks that a peer model's rows are
// found and displayed under the qualified peer/model name whether they
// were recorded under the bare name or the qualified name.
func TestStore_PeerActivityEitherName(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for _, entry := range []store.ActivityLogEntry{
		{Timestamp: time.Unix(1, 0), Model: "muse-glimmer-1.5", Route: "peer", PeerID: "scrappy"},
		{Timestamp: time.Unix(2, 0), Model: "scrappy/muse-glimmer-1.5", Route: "peer", PeerID: "scrappy"},
		{Timestamp: time.Unix(3, 0), Model: "local"},
	} {
		if _, err := st.Activity().Insert(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}

	// The qualified name finds both rows, however they were recorded; the
	// bare name finds only the row recorded bare (new rows are stored
	// qualified, see metricsMonitor.newEntry).
	for _, tc := range []struct {
		query store.ActivityQuery
		want  int
	}{
		{query: store.ActivityQuery{Models: []string{"scrappy/muse-glimmer-1.5"}, Limit: 10}, want: 2},
		{query: store.ActivityQuery{ModelScope: []string{"scrappy/muse-glimmer-1.5"}, Limit: 10}, want: 2},
		{query: store.ActivityQuery{Models: []string{"muse-glimmer-1.5"}, Limit: 10}, want: 1},
	} {
		page, err := st.Activity().List(ctx, tc.query)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != tc.want || len(page.Data) != tc.want {
			t.Fatalf("List(%+v) total = %d, want %d peer rows", tc.query, page.Total, tc.want)
		}
		for _, row := range page.Data {
			if row.Model != "scrappy/muse-glimmer-1.5" {
				t.Errorf("List(%+v) row model = %q, want qualified name", tc.query, row.Model)
			}
		}
	}

	stats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{Model: "scrappy/muse-glimmer-1.5"})
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalRequests != 2 {
		t.Errorf("Stats(qualified) total requests = %d, want 2", stats.TotalRequests)
	}
}

func TestStore_PruneActivity(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer st.Close()

	for i := 0; i < 5; i++ {
		if _, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Timestamp: time.Unix(int64(i), 0), Model: "m"}); err != nil {
			t.Fatalf("InsertActivity: %v", err)
		}
	}
	if err := st.Activity().Prune(ctx, 2); err != nil {
		t.Fatalf("PruneActivity: %v", err)
	}
	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if page.Total != 2 || len(page.Data) != 2 {
		t.Fatalf("page = %+v", page)
	}
	if page.Data[0].ID != 5 || page.Data[1].ID != 4 {
		t.Fatalf("kept IDs = %+v", page.Data)
	}
	stats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{})
	if err != nil {
		t.Fatalf("ActivityStats: %v", err)
	}
	// TotalRequests counts the rows that remain, not the highest ID seen.
	if stats.TotalRequests != 2 {
		t.Fatalf("total requests after prune = %d, want 2", stats.TotalRequests)
	}

	modelStats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{Model: "m"})
	if err != nil {
		t.Fatalf("model ActivityStats: %v", err)
	}
	if modelStats.TotalRequests != 2 {
		t.Fatalf("model total requests after prune = %d, want 2", modelStats.TotalRequests)
	}
}

func TestStore_NewFilePersistsActivity(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "llama-swap.sqlite")

	st, err := New(path, "")
	if err != nil {
		t.Fatalf("New file store: %v", err)
	}
	if _, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Timestamp: time.Unix(1, 0), Model: "m"}); err != nil {
		t.Fatalf("InsertActivity: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st, err = New(path, "")
	if err != nil {
		t.Fatalf("reopen file store: %v", err)
	}
	defer st.Close()
	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	if page.Total != 1 || len(page.Data) != 1 || page.Data[0].Model != "m" {
		t.Fatalf("page = %+v", page)
	}
	stats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{Model: "m"})
	if err != nil {
		t.Fatalf("ActivityStats: %v", err)
	}
	if stats.TotalRequests != 1 {
		t.Fatalf("total requests = %d, want 1", stats.TotalRequests)
	}
}

func TestStore_NewFileUsesWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llama-swap.sqlite")
	st, err := New(path, "")
	if err != nil {
		t.Fatalf("New file store: %v", err)
	}
	defer st.Close()

	var mode string
	if err := st.db.write.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
}

// The overview must read each row in the window once, like Diagnostics does,
// rather than once per bucket. A 30-day window has 721 hourly buckets.
func TestStore_ActivityOverviewScalesWithRows(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// The window starts mid-hour, so its first hourly bucket begins before it.
	start := time.Unix(1800, 0)
	end := start.Add(30 * 24 * time.Hour)
	const rows = 5000
	if _, err := st.db.write.ExecContext(ctx, `
		WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i + 1 < ?)
		INSERT INTO activity (ts_created, model_id, input_tokens) SELECT ? + i * ? / ?, 'm', 1 FROM n`,
		rows, start.Unix(), end.Unix()-start.Unix(), rows); err != nil {
		t.Fatal(err)
	}
	for _, outside := range []time.Time{start.Add(-time.Second), end.Add(time.Second)} {
		if _, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Timestamp: outside, Model: "m"}); err != nil {
			t.Fatal(err)
		}
	}
	filter := store.ActivityFilter{Start: start, End: end}

	fastest := func(run func() error) time.Duration {
		best := time.Duration(math.MaxInt64)
		for range 3 {
			began := time.Now()
			if err := run(); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(began))
		}
		return best
	}
	scan := fastest(func() error {
		_, err := st.Activity().Diagnostics(ctx, filter, 24*time.Hour)
		return err
	})
	var overview store.ActivityOverview
	took := fastest(func() (err error) {
		overview, err = st.Activity().Overview(ctx, filter, 24*time.Hour)
		return err
	})

	var requests int64
	for _, bucket := range overview.Buckets {
		requests += bucket.Requests
	}
	if requests != rows {
		t.Fatalf("overview counted %d requests, want %d", requests, rows)
	}
	if took > 10*scan {
		t.Fatalf("30-day overview of %d rows took %v, a single scan of them %v", rows, took, scan)
	}
}

// A query in flight on an on-disk store must not hold up a write: the
// activity insert runs before a request's handler returns.
func TestStore_ReadsDoNotBlockWrites(t *testing.T) {
	ctx := context.Background()
	st, err := New(filepath.Join(t.TempDir(), "activity.db"), filepath.Join(t.TempDir(), "captures.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Model: "m"}); err != nil {
		t.Fatal(err)
	}
	rows, err := st.db.read.QueryContext(ctx, `SELECT id FROM activity`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("no activity row")
	}

	insertCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := st.Activity().Insert(insertCtx, store.ActivityLogEntry{Model: "m"}); err != nil {
		t.Fatalf("insert while a read is open: %v", err)
	}
	page, err := st.Activity().List(ctx, store.ActivityQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 {
		t.Fatalf("total = %d, want 2", page.Total)
	}

	if _, err := st.db.read.ExecContext(ctx, `DELETE FROM activity`); err == nil {
		t.Fatal("reader pool accepted a write")
	}
	if st.IsInMemory() {
		t.Fatal("file store reported as in memory")
	}
}

func TestStore_InMemorySharesOneConnection(t *testing.T) {
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if st.db.read != st.db.write || st.capturesDB.read != st.capturesDB.write {
		t.Fatal("in-memory store has a separate reader pool")
	}
	if !st.IsInMemory() {
		t.Fatal("in-memory store not reported as in memory")
	}
}
