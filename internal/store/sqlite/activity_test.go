package sqlite

import (
	"context"
	"io/fs"
	"slices"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/pressly/goose/v3"
)

// Every sort key the store package accepts must map to a SQL column here, and
// nothing outside that whitelist may be sortable.
func TestActivity_SortColumnsCoverStoreKeys(t *testing.T) {
	keys := store.ActivitySortKeys()
	for _, key := range keys {
		if _, ok := activitySortColumns[key]; !ok {
			t.Errorf("store sort key %q has no SQL column", key)
		}
	}
	if len(activitySortColumns) != len(keys) {
		t.Errorf("activitySortColumns has %d entries, store has %d keys", len(activitySortColumns), len(keys))
	}
	for key := range activitySortColumns {
		if !store.ValidActivitySortKey(key) {
			t.Errorf("SQL sort column key %q is not a store sort key", key)
		}
	}
}

func TestStore_ActivityTaskRouteRoundTrip(t *testing.T) {
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	in := store.ActivityLogEntry{
		Timestamp: time.Unix(100, 0),
		Model:     "m",
		ReqPath:   "/v1/chat/completions",
		Task:      "chat",
		Route:     "peer",
		PeerID:    "cloud",
		Tokens:    store.TokenMetrics{InputTokens: 3, OutputTokens: 9, ReasoningTokens: 6},
	}
	if _, err := st.Activity().Insert(ctx, in); err != nil {
		t.Fatal(err)
	}
	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1})
	if err != nil || len(page.Data) != 1 {
		t.Fatalf("list = %+v, %v", page, err)
	}
	got := page.Data[0]
	if got.Task != "chat" || got.Route != "peer" || got.PeerID != "cloud" || got.Tokens.ReasoningTokens != 6 {
		t.Errorf("entry = %+v", got)
	}
}

func TestStore_ActivityGPURoundTripAndLegacyRows(t *testing.T) {
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	migrations, err := fs.Sub(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.db.write, migrations)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 9); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.write.ExecContext(ctx, `INSERT INTO activity (ts_created, model_id, req_path) VALUES (10, 'old', '/v1/chat/completions')`); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Model: "split", GPUs: []string{"GPU-0", "GPU-1"}}); err != nil {
		t.Fatal(err)
	}
	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "id", Order: "asc"})
	if err != nil || len(page.Data) != 2 {
		t.Fatalf("list = %+v, %v", page, err)
	}
	if len(page.Data[0].GPUs) != 0 {
		t.Fatalf("legacy row GPUs = %v, want empty", page.Data[0].GPUs)
	}
	if !slices.Equal(page.Data[1].GPUs, []string{"GPU-0", "GPU-1"}) {
		t.Fatalf("stored GPUs = %v", page.Data[1].GPUs)
	}
}

// TestStore_ActivityTaskBackfill checks migration 00004 labels rows recorded
// before the task column existed, and that columns added by later migrations
// leave reasoning tokens and every timing counter unknown (-1).
func TestStore_ActivityTaskBackfill(t *testing.T) {
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	migrations, err := fs.Sub(migrationFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.db.write, migrations)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 3); err != nil {
		t.Fatalf("down to 3: %v", err)
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/embeddings", "/v1/audio/speech", "/upstream/m/props"} {
		if _, err := st.db.write.ExecContext(ctx, `INSERT INTO activity (ts_created, model_id, req_path) VALUES (1, 'm', ?)`, path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("up: %v", err)
	}

	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "id", Order: "asc"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"/v1/chat/completions": "chat",
		"/v1/embeddings":       "embedding",
		"/v1/audio/speech":     "speech",
		"/upstream/m/props":    "",
	}
	if len(page.Data) != len(want) {
		t.Fatalf("got %d rows, want %d", len(page.Data), len(want))
	}
	for _, e := range page.Data {
		if e.Task != want[e.ReqPath] {
			t.Errorf("%s task = %q, want %q", e.ReqPath, e.Task, want[e.ReqPath])
		}
		if e.Tokens.ReasoningTokens != -1 {
			t.Errorf("%s reasoning = %d, want -1", e.ReqPath, e.Tokens.ReasoningTokens)
		}
		if e.Tokens.PromptMs != -1 || e.Tokens.DecodeMs != -1 ||
			e.Tokens.QueueMs != -1 || e.Tokens.CacheRestoreMs != -1 {
			t.Errorf("%s timings = %d/%d/%d/%d, want all -1 (migration defaults)",
				e.ReqPath, e.Tokens.PromptMs, e.Tokens.DecodeMs, e.Tokens.QueueMs, e.Tokens.CacheRestoreMs)
		}
	}
}

// TestStore_ActivityTimingDurations checks the request timing columns
// round-trip - including a genuine reported zero and unknown (-1) rows -
// and that they sort. Rows predating the columns are covered by
// TestStore_ActivityTaskBackfill.
func TestStore_ActivityTimingDurations(t *testing.T) {
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	entries := []store.ActivityLogEntry{
		// gufo stream capture values: 59ms queue, 55ms KV restore.
		{Timestamp: time.Unix(100, 0), Model: "m",
			Tokens: store.TokenMetrics{PromptMs: 7169, DecodeMs: 9806, QueueMs: 59, CacheRestoreMs: 55}},
		// Warm server: zeros are real measurements, not unknown.
		{Timestamp: time.Unix(101, 0), Model: "m",
			Tokens: store.TokenMetrics{PromptMs: 2, DecodeMs: 30, QueueMs: 0, CacheRestoreMs: 0}},
		// Server that reports none of them.
		{Timestamp: time.Unix(102, 0), Model: "m",
			Tokens: store.TokenMetrics{PromptMs: -1, DecodeMs: -1, QueueMs: -1, CacheRestoreMs: -1}},
	}
	for _, entry := range entries {
		if _, err := st.Activity().Insert(ctx, entry); err != nil {
			t.Fatalf("InsertActivity: %v", err)
		}
	}

	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "id", Order: "asc"})
	if err != nil || len(page.Data) != 3 {
		t.Fatalf("list = %+v, %v", page, err)
	}
	want := [][4]int{
		{7169, 9806, 59, 55},
		{2, 30, 0, 0},
		{-1, -1, -1, -1},
	}
	for i, w := range want {
		g := page.Data[i].Tokens
		if g.PromptMs != w[0] || g.DecodeMs != w[1] || g.QueueMs != w[2] || g.CacheRestoreMs != w[3] {
			t.Errorf("row %d timings = %d/%d/%d/%d, want %d/%d/%d/%d",
				i, g.PromptMs, g.DecodeMs, g.QueueMs, g.CacheRestoreMs, w[0], w[1], w[2], w[3])
		}
	}

	// Every timing column sorts: -1 unknown first ascending, reported
	// zeros ahead of real measurements.
	sorts := map[string][3]int{
		"prompt_ms":        {-1, 2, 7169},
		"decode_ms":        {-1, 30, 9806},
		"queue_ms":         {-1, 0, 59},
		"cache_restore_ms": {-1, 0, 55},
	}
	for key, want := range sorts {
		sorted, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: key, Order: "asc"})
		if err != nil || len(sorted.Data) != 3 {
			t.Fatalf("sort %s: %v", key, err)
		}
		for i, w := range want {
			var got int
			switch key {
			case "prompt_ms":
				got = sorted.Data[i].Tokens.PromptMs
			case "decode_ms":
				got = sorted.Data[i].Tokens.DecodeMs
			case "queue_ms":
				got = sorted.Data[i].Tokens.QueueMs
			case "cache_restore_ms":
				got = sorted.Data[i].Tokens.CacheRestoreMs
			}
			if got != w {
				t.Errorf("sort %s asc row %d = %d, want %d", key, i, got, w)
			}
		}
	}
}

// TestStore_ActivityDraftRounds checks draft_rounds round-trips, that old rows
// (backfilled to -1) list as unknown, and that the per-round sort keys order
// by the ratio rather than the raw token counts.
func TestStore_ActivityDraftRounds(t *testing.T) {
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	entries := []store.ActivityLogEntry{
		// 120 accepted over 60 rounds = 2.00 per round.
		{Timestamp: time.Unix(100, 0), Model: "m",
			Tokens: store.TokenMetrics{DraftTokens: 240, DraftAccTokens: 120, DraftRounds: 60}},
		// 100 accepted over 10 rounds = 10.00 per round: fewer accepted
		// tokens, a higher per-round ratio than the row above.
		{Timestamp: time.Unix(101, 0), Model: "m",
			Tokens: store.TokenMetrics{DraftTokens: 100, DraftAccTokens: 100, DraftRounds: 10}},
		// No round count: unknown, sorts last ascending.
		{Timestamp: time.Unix(102, 0), Model: "m",
			Tokens: store.TokenMetrics{DraftTokens: 500, DraftAccTokens: 500, DraftRounds: -1}},
	}
	for _, entry := range entries {
		if _, err := st.Activity().Insert(ctx, entry); err != nil {
			t.Fatalf("InsertActivity: %v", err)
		}
	}

	page, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "id", Order: "asc"})
	if err != nil || len(page.Data) != 3 {
		t.Fatalf("list = %+v, %v", page, err)
	}
	for i, want := range []int{60, 10, -1} {
		if got := page.Data[i].Tokens.DraftRounds; got != want {
			t.Errorf("row %d draft rounds = %d, want %d", i, got, want)
		}
	}
	asc, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "draft_acc_per_round", Order: "asc"})
	if err != nil {
		t.Fatalf("sort draft_acc_per_round: %v", err)
	}
	var gotRatios []int
	for _, e := range asc.Data {
		gotRatios = append(gotRatios, e.Tokens.DraftRounds)
	}
	// Unknown (rounds -1 -> ratio 0) first, then 2.00, then 10.00. Raw
	// accepted-token ordering would be 100, 120, 500 (rounds 10, 60, -1).
	if len(gotRatios) != 3 || gotRatios[0] != -1 || gotRatios[1] != 60 || gotRatios[2] != 10 {
		t.Fatalf("draft_acc_per_round asc ordered by rounds %v, want [-1 60 10]", gotRatios)
	}

	desc, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 10, Page: 1, Sort: "draft_per_round", Order: "desc"})
	if err != nil {
		t.Fatalf("sort draft_per_round: %v", err)
	}
	// Drafted per round: 10.00 (100/10), 4.00 (240/60), then unknown.
	if desc.Data[0].Tokens.DraftRounds != 10 || desc.Data[1].Tokens.DraftRounds != 60 || desc.Data[2].Tokens.DraftRounds != -1 {
		t.Fatalf("draft_per_round desc = %+v", desc.Data)
	}
}

// The index walk must list the same models as grouping every row, including
// rows without a model, models seen under several peers, and a peer request
// recorded under its qualified name.
func TestActivity_RecordedModelsMatchesFullScan(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rows := []struct{ model, peer string }{
		{"", ""}, {"", "p1"}, {"a", ""}, {"a", ""}, {"a", "p1"}, {"a", "p2"},
		{"p1/a", "p1"}, {"p1/a", ""}, {"b", "p2"}, {"b", "p2"}, {"c", ""}, {"z/y", "z"},
	}
	for _, row := range rows {
		if _, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Model: row.model, PeerID: row.peer}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := st.activity.activityRecordedModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scan, err := st.db.read.QueryContext(ctx, `
		SELECT (`+activityModelID+`) AS qualified_model, MAX(peer_id)
		FROM activity WHERE model_id != '' GROUP BY qualified_model ORDER BY qualified_model`)
	if err != nil {
		t.Fatal(err)
	}
	defer scan.Close()
	want := []store.RecordedActivityModel{}
	for scan.Next() {
		var model store.RecordedActivityModel
		if err := scan.Scan(&model.ID, &model.PeerID); err != nil {
			t.Fatal(err)
		}
		want = append(want, model)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("recorded models = %v, want %v", got, want)
	}
	if len(want) != 6 {
		t.Fatalf("full scan found %v, want 6 models", want)
	}
}
