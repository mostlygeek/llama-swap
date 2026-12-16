//go:build sqlite_load

package sqlite

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

// loadRows is the size of the activity table, close to the 630k-row database
// that showed requests stalling behind the Activity graphs (PR #1484).
const loadRows = 500_000

// While the Activity page's heaviest queries run back to back on a large
// on-disk database, activity inserts must keep returning promptly. A request
// persists its activity row before its handler returns, under a 5 s
// deadline, so a slow insert delays the response and a timed-out one loses
// the row.
//
// Run it with:
//
//	go test -tags sqlite_load -run TestStore_LoadReadsDoNotDelayWrites -v ./internal/store/sqlite/
func TestStore_LoadReadsDoNotDelayWrites(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := New(filepath.Join(dir, "activity.db"), filepath.Join(dir, "captures.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	end := time.Now().Truncate(time.Second)
	start := end.Add(-30 * 24 * time.Hour)
	began := time.Now()
	if _, err := st.db.write.ExecContext(ctx, `
		WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i + 1 < ?)
		INSERT INTO activity (ts_created, model_id, req_path, task, resp_status_code,
		                      input_tokens, cache_tokens, output_tokens, duration_ms,
		                      prompt_per_second, tokens_per_second)
		SELECT ? + i * ? / ?, 'model-' || (i % 8), '/v1/chat/completions', 'chat',
		       CASE WHEN i % 50 = 0 THEN 500 ELSE 200 END,
		       100 + i % 4000, i % 1000, 50 + i % 900, 200 + i % 20000,
		       500 + i % 1500, 20 + i % 80
		FROM n`,
		loadRows, start.Unix(), end.Unix()-start.Unix(), loadRows); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d rows in %s", loadRows, time.Since(began).Round(time.Millisecond))

	filter := store.ActivityFilter{Start: start, End: end}
	reads := []struct {
		name string
		run  func(context.Context) error
	}{
		{"overview 30d", func(ctx context.Context) error {
			_, err := st.Activity().Overview(ctx, filter, time.Hour)
			return err
		}},
		{"diagnostics 30d", func(ctx context.Context) error {
			_, err := st.Activity().Diagnostics(ctx, filter, 24*time.Hour)
			return err
		}},
		{"stats", func(ctx context.Context) error {
			_, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{})
			return err
		}},
		{"list page", func(ctx context.Context) error {
			_, err := st.Activity().List(ctx, store.ActivityQuery{Limit: 50})
			return err
		}},
	}

	// Readers loop until the writer is done, so every insert overlaps them.
	readCtx, stopReads := context.WithCancel(ctx)
	var (
		wg        sync.WaitGroup
		readCount atomic.Int64
		readErr   error
		errOnce   sync.Once
	)
	finished := make([]atomic.Int64, len(reads))
	for r, read := range reads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for readCtx.Err() == nil {
				t0 := time.Now()
				if err := read.run(readCtx); err != nil {
					if readCtx.Err() == nil {
						errOnce.Do(func() { readErr = err })
					}
					return
				}
				readCount.Add(1)
				finished[r].Add(1)
				t.Logf("%-16s %s", read.name, time.Since(t0).Round(time.Millisecond))
			}
		}()
	}

	// Let the first slow reads get underway before writing.
	time.Sleep(100 * time.Millisecond)
	// Keep writing until each read has run to completion twice, so inserts
	// overlap the slow ones too.
	readsDone := func() bool {
		for r := range finished {
			if finished[r].Load() < 2 {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(2 * time.Minute)
	var slowest, total time.Duration
	inserts := 0
	for i := 0; i < 100 || !readsDone(); i++ {
		if time.Now().After(deadline) {
			stopReads()
			wg.Wait()
			t.Fatal("reads did not finish twice within 2 minutes")
		}
		insertCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		t0 := time.Now()
		_, err := st.Activity().Insert(insertCtx, store.ActivityLogEntry{Model: "model-0", ReqPath: "/v1/chat/completions"})
		took := time.Since(t0)
		cancel()
		if err != nil {
			stopReads()
			wg.Wait()
			t.Fatalf("insert %d after %s: %v", i, took.Round(time.Millisecond), err)
		}
		slowest = max(slowest, took)
		total += took
		inserts++
		time.Sleep(20 * time.Millisecond)
	}
	stopReads()
	wg.Wait()
	if readErr != nil {
		t.Fatalf("read: %v", readErr)
	}

	t.Logf("%d inserts alongside %d reads: mean %s, slowest %s",
		inserts, readCount.Load(), (total / time.Duration(inserts)).Round(time.Microsecond), slowest.Round(time.Microsecond))
	if readCount.Load() == 0 {
		t.Fatal("no read finished while the inserts ran")
	}
	// An insert waits for nothing but the WAL append and an occasional
	// checkpoint; queued behind an Overview it would take seconds.
	if slowest > 250*time.Millisecond {
		t.Fatalf("slowest insert took %s, want under 250ms", slowest)
	}
}
