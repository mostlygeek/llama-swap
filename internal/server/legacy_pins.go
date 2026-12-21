package server

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/mostlygeek/llama-swap/internal/store"
	_ "modernc.org/sqlite" // reads the pre-port legacy activity database
)

// MigrateLegacyPinnedCaptures carries pins recorded by the pre-port store
// (fork table pinned_captures, zstd+CBOR blobs keyed by activity row ID) into
// the new captures database: each blob is decoded, stored under a fresh
// capture ID, pinned, and linked back to its activity row. Successfully
// imported rows are deleted from the legacy table so the import runs at most
// once.
//
// The import is skipped entirely when captures are not persisted: with an
// in-memory captures store the imported pins would vanish on the next
// restart, so the legacy rows stay on disk untouched for a future run with
// persistCaptures enabled.
//
// Best-effort per row: a blob that fails to decode is dropped with a count
// in the returned error, and rows whose store write failed are left in the
// legacy table for a retry. It is called at startup and after every config
// reload that reopened the store.
func MigrateLegacyPinnedCaptures(st store.Store, activityPath, capturesPath string) error {
	if activityPath == "" || capturesPath == "" {
		return nil
	}
	if _, err := os.Stat(activityPath); err != nil {
		return nil // no legacy database (in-memory or fresh install)
	}

	db, err := sql.Open("sqlite", activityPath)
	if err != nil {
		return fmt.Errorf("legacy pins: %w", err)
	}
	defer db.Close()

	rows, err := db.Query(`SELECT activity_id, ts_pinned, data FROM pinned_captures`)
	if err != nil {
		return nil // no legacy table: nothing to do
	}
	type legacyRow struct {
		activityID int
		ts         int64
		data       []byte
	}
	var legacy []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(&r.activityID, &r.ts, &r.data); err == nil {
			legacy = append(legacy, r)
		}
	}
	rows.Close() // #nosec G104 -- best-effort close; rows were already scanned
	if len(legacy) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	imported, dropped, kept := 0, 0, 0
	for _, r := range legacy {
		// Legacy blobs were CBOR of the pre-port ReqRespCapture, whose ID
		// field was an int; decode into that shape (fxamacker keys by field
		// name, so the same field order works).
		var legacyCap struct {
			ID          int
			ReqPath     string
			ReqHeaders  map[string]string
			ReqBody     []byte
			RespHeaders map[string]string
			RespBody    []byte
		}
		cborBytes, err := zstdDec.DecodeAll(r.data, nil)
		if err != nil {
			dropped++
			continue
		}
		if err := cbor.Unmarshal(cborBytes, &legacyCap); err != nil {
			dropped++
			continue
		}
		ts := time.Unix(r.ts, 0)
		capture := &ReqRespCapture{
			ID:          store.NewCaptureID(ts),
			ReqPath:     legacyCap.ReqPath,
			ReqHeaders:  legacyCap.ReqHeaders,
			ReqBody:     legacyCap.ReqBody,
			RespHeaders: legacyCap.RespHeaders,
			RespBody:    legacyCap.RespBody,
		}
		compressed, uncompressed, err := compressCapture(capture)
		if err != nil {
			dropped++
			continue
		}
		if err := st.Captures().Put(ctx, store.CaptureEntry{
			ID:                capture.ID,
			Timestamp:         ts,
			Data:              compressed,
			UncompressedBytes: int64(uncompressed),
		}); err != nil {
			kept++ // retried on the next startup
			continue
		}
		if err := st.Captures().Pin(ctx, capture.ID); err != nil {
			kept++
			continue
		}
		// Link the capture back to its activity row, so the UI can still
		// reach it by the activity ID it was pinned from. A row lost to
		// activity pruning cannot be surfaced; its capture stays pinned.
		_, _ = db.ExecContext(ctx, `UPDATE activity SET capture_id = ? WHERE id = ?`, capture.ID, r.activityID)
		if _, err := db.ExecContext(ctx, `DELETE FROM pinned_captures WHERE activity_id = ?`, r.activityID); err != nil {
			kept++ // retried on the next startup (Put will reject the duplicate)
			continue
		}
		imported++
	}

	switch {
	case kept > 0:
		return fmt.Errorf("legacy pins: imported %d, dropped %d undecodable, kept %d for retry (store write failed)", imported, dropped, kept)
	case dropped > 0:
		return fmt.Errorf("legacy pins: imported %d, dropped %d undecodable pins", imported, dropped)
	}
	return nil
}
