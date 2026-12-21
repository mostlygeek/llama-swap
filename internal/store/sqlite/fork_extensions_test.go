package sqlite

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forkStatsEntry builds an activity entry for the fork-extension tests.
func forkStatsEntry(model string, at time.Time, promptRate, genRate float64) store.ActivityLogEntry {
	return store.ActivityLogEntry{
		Timestamp: at,
		Model:     model,
		ReqPath:   "/v1/chat/completions",
		Tokens: store.TokenMetrics{
			InputTokens:     100,
			OutputTokens:    50,
			CachedTokens:    20,
			PromptPerSecond: promptRate,
			TokensPerSecond: genRate,
		},
		DurationMs: 250,
	}
}

// TestStore_ActivityStatsForkFields verifies the Stats page extensions: the
// recorded time range and per-model rollups with nil rates when unreported.
func TestStore_ActivityStatsForkFields(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()

	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	_, err = st.Activity().Insert(ctx, forkStatsEntry("m1", base, 100, 50))
	require.NoError(t, err)
	_, err = st.Activity().Insert(ctx, forkStatsEntry("m1", base.Add(time.Minute), 200, 25))
	require.NoError(t, err)
	// m2 reports no rates: its rollup keeps nil speed pointers.
	_, err = st.Activity().Insert(ctx, forkStatsEntry("m2", base.Add(2*time.Minute), -1, -1))
	require.NoError(t, err)

	stats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{})
	require.NoError(t, err)

	require.NotNil(t, stats.FirstTimestamp)
	require.NotNil(t, stats.LastTimestamp)
	assert.WithinDuration(t, base, *stats.FirstTimestamp, time.Second)
	assert.WithinDuration(t, base.Add(2*time.Minute), *stats.LastTimestamp, time.Second)

	require.Len(t, stats.Models, 2)
	byModel := map[string]store.ActivityModelStats{}
	for _, m := range stats.Models {
		byModel[m.Model] = m
	}
	m1 := byModel["m1"]
	require.NotNil(t, m1)
	assert.Equal(t, 2, m1.Requests)
	assert.Equal(t, 200, m1.InputTokens)
	assert.Equal(t, 100, m1.OutputTokens)
	assert.Equal(t, 40, m1.CachedTokens)
	require.NotNil(t, m1.AvgPromptSpeed)
	assert.InDelta(t, 150, *m1.AvgPromptSpeed, 1e-9, "average of 100 and 200")
	require.NotNil(t, m1.AvgGenSpeed)
	assert.InDelta(t, 37.5, *m1.AvgGenSpeed, 1e-9, "average of 50 and 25")
	assert.Equal(t, int64(500), m1.TotalDurationMs)
	assert.WithinDuration(t, base.Add(time.Minute), m1.LastUsed, time.Second)

	m2 := byModel["m2"]
	require.NotNil(t, m2)
	assert.Nil(t, m2.AvgPromptSpeed, "no reported rate stays nil")
	assert.Nil(t, m2.AvgGenSpeed)
}

// TestStore_ActivityGet verifies the fork's single-row Get.
func TestStore_ActivityGet(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()

	inserted, err := st.Activity().Insert(ctx, forkStatsEntry("m1", time.Now(), 1, 1))
	require.NoError(t, err)

	got, found, err := st.Activity().Get(ctx, inserted.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "m1", got.Model)

	_, found, err = st.Activity().Get(ctx, inserted.ID+999)
	require.NoError(t, err)
	assert.False(t, found)
}

// TestStore_CapturePins verifies the fork's pin extension: pins survive
// independent of capture lifetime, pinning unknown IDs is not an error, and
// Prune never deletes pinned captures.
func TestStore_CapturePins(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()
	now := time.Now()

	put := func(id string) {
		require.NoError(t, st.Captures().Put(ctx, store.CaptureEntry{
			ID: id, Timestamp: now, Data: []byte{1, 2, 3}, UncompressedBytes: 3,
		}))
	}
	put("cap-1")
	put("cap-2")

	require.NoError(t, st.Captures().Pin(ctx, "cap-2"))
	// Pinning an unknown ID is recorded (a pin just before its Put must win).
	require.NoError(t, st.Captures().Pin(ctx, "cap-unknown"))

	pinned, err := st.Captures().PinnedIDs(ctx)
	require.NoError(t, err)
	assert.True(t, pinned["cap-2"])
	assert.True(t, pinned["cap-unknown"])
	assert.False(t, pinned["cap-1"])

	// Pruning below the total size deletes only the unpinned capture.
	require.NoError(t, st.Captures().Prune(ctx, 3))
	_, found, err := st.Captures().Get(ctx, "cap-2")
	require.NoError(t, err)
	assert.True(t, found, "pinned capture must survive pruning")
	_, found, err = st.Captures().Get(ctx, "cap-1")
	require.NoError(t, err)
	assert.False(t, found, "unpinned capture is pruned first")

	// Unpin clears the flag.
	require.NoError(t, st.Captures().Unpin(ctx, "cap-2"))
	pinned, err = st.Captures().PinnedIDs(ctx)
	require.NoError(t, err)
	assert.False(t, pinned["cap-2"])
}

// openRawLegacy applies the fork's five pre-port migrations to a fresh file,
// reproducing what a database written by the old store looks like. The SQL
// files are the exact ones the old store embedded, served from the testdata
// directory root.
var legacyForkMigrations = os.DirFS("legacy_migrations_testdata")

func openRawLegacy(t *testing.T, path string) (pools, error) {
	t.Helper()
	return openDB(context.Background(), path, legacyForkMigrations, ".")
}

func TestStore_LegacyForkDatabaseMigrates(t *testing.T) {
	path := t.TempDir() + "/legacy.db"
	// Build the legacy schema by hand: fork migrations 00001-00005 plus a
	// populated pinned_captures table and one activity row.
	p, err := openRawLegacy(t, path)
	require.NoError(t, err)
	_, err = p.write.Exec(`INSERT INTO activity (ts_created, model_id) VALUES (1, 'legacy-model')`)
	require.NoError(t, err)
	_, err = p.write.Exec(`INSERT INTO pinned_captures (activity_id, ts_pinned, model_id, req_path, data)
		VALUES (1, 2, 'legacy-model', '/v1/chat/completions', X'00')`)
	require.NoError(t, err)
	require.NoError(t, p.Close())

	st, err := New(path, "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()

	page, err := st.Activity().List(ctx, store.ActivityQuery{})
	require.NoError(t, err)
	require.Len(t, page.Data, 1)
	assert.Equal(t, "legacy-model", page.Data[0].Model)
}

// TestStore_PruneSkipsPinnedBelowCutoff pins the exact bug class the
// rowid-batched prune must avoid: a pinned capture at the oldest rowid sits
// below any prune cutoff, and the rows actually deleted must match the rows
// walked (a range delete would remove the pinned one and corrupt Size).
func TestStore_PruneSkipsPinnedBelowCutoff(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()
	now := time.Now()

	put := func(id string, size int) {
		require.NoError(t, st.Captures().Put(ctx, store.CaptureEntry{
			ID: id, Timestamp: now, Data: make([]byte, size), UncompressedBytes: int64(size),
		}))
	}
	put("old-pinned", 100) // rowid 1: oldest, pinned
	put("mid", 100)        // rowid 2
	put("new", 100)        // rowid 3
	require.NoError(t, st.Captures().Pin(ctx, "old-pinned"))

	// Budget 150 of 300 total: both unpinned rows (200 bytes) must be freed
	// to get under budget; the pinned oldest capture must survive and Size
	// must stay consistent with what actually remains.
	require.NoError(t, st.Captures().Prune(ctx, 150))

	size := st.Captures().Size()
	assert.Equal(t, int64(100), size.Compressed, "only the pinned row remains")

	got, found, err := st.Captures().Get(ctx, "old-pinned")
	require.NoError(t, err)
	require.True(t, found, "the oldest pinned capture must survive a prune below its rowid")
	assert.Len(t, got.Data, 100)
	_, found, _ = st.Captures().Get(ctx, "mid")
	assert.False(t, found)
	_, found, _ = st.Captures().Get(ctx, "new")
	assert.False(t, found)
}
