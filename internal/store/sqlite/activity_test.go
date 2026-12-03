package sqlite

import (
	"context"
	"io/fs"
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

// TestStore_ActivityTaskBackfill checks migration 00004 labels rows recorded
// before the task column existed, and leaves reasoning tokens unknown.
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
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.db, migrations)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 3); err != nil {
		t.Fatalf("down to 3: %v", err)
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/embeddings", "/v1/audio/speech", "/upstream/m/props"} {
		if _, err := st.db.ExecContext(ctx, `INSERT INTO activity (ts_created, model_id, req_path) VALUES (1, 'm', ?)`, path); err != nil {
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
			Tokens: store.TokenMetrics{DraftTokens: 240, DraftAccTokens: 120, DraftRounds: 60, PromptMs: 7169, DecodeMs: 9806}},
		// 100 accepted over 10 rounds = 10.00 per round: fewer accepted
		// tokens, a higher per-round ratio than the row above.
		{Timestamp: time.Unix(101, 0), Model: "m",
			Tokens: store.TokenMetrics{DraftTokens: 100, DraftAccTokens: 100, DraftRounds: 10}},
		// No round count: unknown, sorts last ascending. Phase durations
		// are left Go-zero here; only rows written without an explicit
		// value by the pre-migration INSERT (or metrics.go's sentinel)
		// read -1, checked in TestStore_ActivityTaskBackfill's table.
		{Timestamp: time.Unix(102, 0), Model: "m",
			Tokens: store.TokenMetrics{DraftTokens: 500, DraftAccTokens: 500, DraftRounds: -1, PromptMs: -1, DecodeMs: -1}},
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
	if got := page.Data[0].Tokens; got.PromptMs != 7169 || got.DecodeMs != 9806 {
		t.Errorf("phase durations = %d/%d, want 7169/9806", got.PromptMs, got.DecodeMs)
	}
	if got := page.Data[2].Tokens; got.PromptMs != -1 || got.DecodeMs != -1 {
		t.Errorf("row 2 phase durations = %d/%d, want -1/-1 (migration default)", got.PromptMs, got.DecodeMs)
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
