package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// legacyPinsFixture writes a pre-port activity database: the fork's five
// original migrations, one activity row, and one pinned_captures blob
// encoded in the old int-ID ReqRespCapture shape.
func legacyPinsFixture(t *testing.T, dir string, legacyBlob []byte) string {
	t.Helper()
	path := dir + "/legacy.db"
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()

	stmts := []string{
		`CREATE TABLE activity (id INTEGER PRIMARY KEY AUTOINCREMENT, ts_created INTEGER NOT NULL,
			model_id TEXT NOT NULL, req_path TEXT NOT NULL DEFAULT '', resp_content_type TEXT NOT NULL DEFAULT '',
			resp_status_code INTEGER NOT NULL DEFAULT 0, cache_tokens INTEGER NOT NULL DEFAULT 0,
			draft_tokens INTEGER NOT NULL DEFAULT 0, draft_acc_tokens INTEGER NOT NULL DEFAULT 0,
			input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
			prompt_per_second REAL NOT NULL DEFAULT 0, tokens_per_second REAL NOT NULL DEFAULT 0,
			duration_ms INTEGER NOT NULL DEFAULT 0, error_msg TEXT NOT NULL DEFAULT '', metadata_json TEXT NOT NULL DEFAULT '{}')`,
		`CREATE TABLE pinned_captures (activity_id INTEGER PRIMARY KEY, ts_pinned INTEGER NOT NULL,
			model_id TEXT NOT NULL DEFAULT '', req_path TEXT NOT NULL DEFAULT '', data BLOB NOT NULL)`,
		`ALTER TABLE activity ADD COLUMN src TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE cache (key TEXT PRIMARY KEY, data BLOB, ttl_seconds INTEGER, ts_created INTEGER)`,
		`CREATE INDEX idx_activity_src_created_id ON activity (src, ts_created DESC, id DESC)`,
		// The version table the old store's goose provider maintained —
		// exactly the schema goose v3.27 creates (tstamp column, plus the
		// zero version row it inserts at initialization).
		`CREATE TABLE goose_db_version (id INTEGER PRIMARY KEY AUTOINCREMENT, version_id INTEGER NOT NULL, is_applied INTEGER NOT NULL, tstamp TIMESTAMP DEFAULT (datetime('now')))`,
		`INSERT INTO goose_db_version (version_id, is_applied, tstamp) VALUES (0, 1, '2026-10-01 00:00:00'), (1, 1, '2026-10-01 00:00:00'), (2, 1, '2026-10-01 00:00:01'), (3, 1, '2026-10-01 00:00:02'), (4, 1, '2026-10-01 00:00:03'), (5, 1, '2026-10-01 00:00:04')`,
		`INSERT INTO activity (ts_created, model_id, req_path) VALUES (1, 'm1', '/v1/chat/completions')`,
	}
	for _, q := range stmts {
		_, err := db.Exec(q)
		require.NoError(t, err)
	}

	ins, err := db.Prepare(`INSERT INTO pinned_captures (activity_id, ts_pinned, model_id, req_path, data) VALUES (1, 2, 'm1', '/v1/chat/completions', ?)`)
	require.NoError(t, err)
	_, err = ins.Exec(legacyBlob)
	require.NoError(t, err)
	return path
}

// encodeLegacyBlob builds a zstd+CBOR blob of the OLD int-ID capture struct,
// exactly what the pre-port store wrote.
func encodeLegacyBlob(t *testing.T, capture map[string]any) []byte {
	t.Helper()
	cborBytes, err := cbor.Marshal(capture)
	require.NoError(t, err)
	return zstdEnc.EncodeAll(cborBytes, nil)
}

func TestServer_MigrateLegacyPinnedCaptures(t *testing.T) {
	good := encodeLegacyBlob(t, map[string]any{
		"ID":          1,
		"ReqPath":     "/v1/chat/completions",
		"ReqBody":     []byte(`{"prompt":"legacy"}`),
		"ReqHeaders":  map[string]string{"Content-Type": "application/json"},
		"RespHeaders": map[string]string{"Content-Type": "application/json"},
		"RespBody":    []byte(`{"ok":true}`),
	})
	undecodable := []byte("not a zstd cbor blob")

	t.Run("import with persisted captures", func(t *testing.T) {
		dir := t.TempDir()
		activityPath := legacyPinsFixture(t, dir, good)
		st, err := sqlite.New(activityPath, dir+"/captures.db")
		require.NoError(t, err)
		defer st.Close()

		require.NoError(t, MigrateLegacyPinnedCaptures(st, activityPath, dir+"/captures.db"))

		// The activity row links to a capture, the capture is stored and
		// pinned, and the legacy table is emptied.
		row, found, err := st.Activity().Get(context.Background(), 1)
		require.NoError(t, err)
		require.True(t, found)
		require.NotEmpty(t, row.CaptureID)

		entry, found, err := st.Captures().Get(context.Background(), row.CaptureID)
		require.NoError(t, err)
		require.True(t, found, "imported capture must be stored")
		cap, err := decompressCapture(entry.Data)
		require.NoError(t, err)
		assert.Equal(t, "/v1/chat/completions", cap.ReqPath)
		assert.Equal(t, []byte(`{"prompt":"legacy"}`), cap.ReqBody)

		pinned, err := st.Captures().PinnedIDs(context.Background())
		require.NoError(t, err)
		assert.True(t, pinned[row.CaptureID])

		var count int
		db, err := sql.Open("sqlite", activityPath)
		require.NoError(t, err)
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM pinned_captures`).Scan(&count))
		db.Close()
		assert.Zero(t, count, "imported rows are cleared so the import runs once")

		// A second run is a no-op.
		require.NoError(t, MigrateLegacyPinnedCaptures(st, activityPath, dir+"/captures.db"))
	})

	t.Run("undecodable blob is dropped with an error", func(t *testing.T) {
		dir := t.TempDir()
		activityPath := legacyPinsFixture(t, dir, undecodable)
		st, err := sqlite.New(activityPath, dir+"/captures.db")
		require.NoError(t, err)
		defer st.Close()

		err = MigrateLegacyPinnedCaptures(st, activityPath, dir+"/captures.db")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dropped 1")
	})

	t.Run("skipped when captures are not persisted", func(t *testing.T) {
		dir := t.TempDir()
		activityPath := legacyPinsFixture(t, dir, good)
		st, err := sqlite.New(activityPath, "")
		require.NoError(t, err)
		defer st.Close()

		require.NoError(t, MigrateLegacyPinnedCaptures(st, activityPath, ""))

		// The legacy rows must survive: importing into a memory-only
		// captures store would lose them on restart.
		pinned, err := st.Captures().PinnedIDs(context.Background())
		require.NoError(t, err)
		assert.Empty(t, pinned)
	})
}

// The pinned capture stays reachable through the API after the migration:
// activity row → capture_id → stored capture.
func TestServer_LegacyPinVisibleViaAPI(t *testing.T) {
	good := encodeLegacyBlob(t, map[string]any{
		"ID":      1,
		"ReqPath": "/v1/chat/completions",
		"ReqBody": []byte(`{"prompt":"legacy"}`),
	})
	dir := t.TempDir()
	activityPath := legacyPinsFixture(t, dir, good)
	st, err := sqlite.New(activityPath, dir+"/captures.db")
	require.NoError(t, err)
	defer st.Close()
	require.NoError(t, MigrateLegacyPinnedCaptures(st, activityPath, dir+"/captures.db"))

	s := newTestServer(newStubRouter([]string{"m1"}, "served"), newStubRouter(nil, ""))
	// Swap the server's store for the migrated one and rebuild the monitor.
	s.store = st
	s.metrics = newMetricsMonitor(logmon.NewWriter(nil), 10, 5, st, nil)

	var seen atomic.Bool
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/activity", nil))
	require.Equal(t, 200, w.Code)
	if !seen.Load() {
		// The activity row from the legacy DB is listed with a capture id.
		var page struct {
			Data []struct {
				ID        int    `json:"id"`
				CaptureID string `json:"capture_id"`
				Pinned    bool   `json:"pinned"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.Len(t, page.Data, 1)
		assert.NotEmpty(t, page.Data[0].CaptureID)
		assert.True(t, page.Data[0].Pinned)
	}
}
