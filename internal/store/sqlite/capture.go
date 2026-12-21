package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

// captureRepository implements store.CaptureRepository over the captures
// table of its own database.
//
// It keeps the compressed and uncompressed totals in memory, read once when
// the database is opened, so Prune only touches the table when a write
// pushed the compressed total over the limit. mu serializes every write with
// its update to total. Writes go to db, and Get and Has to read.
type captureRepository struct {
	db   *sql.DB
	read *sql.DB

	mu    sync.Mutex
	total store.CaptureSize
}

var _ store.CaptureRepository = (*captureRepository)(nil)

// hasBatchSize bounds how many ids one Has query binds, keeping each query
// well under SQLite's bound-parameter limit.
const hasBatchSize = 500

func newCaptureRepository(ctx context.Context, db pools) (*captureRepository, error) {
	r := &captureRepository{db: db.write, read: db.read}
	if err := r.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(compressed_bytes), 0), COALESCE(SUM(uncompressed_bytes), 0)
		FROM captures`,
	).Scan(&r.total.Compressed, &r.total.Uncompressed); err != nil {
		return nil, fmt.Errorf("read captures size: %w", err)
	}
	return r, nil
}

func (r *captureRepository) Put(ctx context.Context, entry store.CaptureEntry) error {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	// ON CONFLICT DO NOTHING turns a duplicate id into zero affected rows
	// rather than a driver-specific constraint error.
	res, err := r.db.ExecContext(ctx, `
		INSERT INTO captures (id, ts_created, compressed_bytes, uncompressed_bytes, data)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO NOTHING`,
		entry.ID, entry.Timestamp.Unix(), len(entry.Data), entry.UncompressedBytes, entry.Data,
	)
	if err != nil {
		return fmt.Errorf("put capture: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("put capture: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("put capture %s: %w", entry.ID, store.ErrCaptureExists)
	}
	r.total.Compressed += int64(len(entry.Data))
	r.total.Uncompressed += entry.UncompressedBytes
	return nil
}

func (r *captureRepository) Get(ctx context.Context, id string) (store.CaptureEntry, bool, error) {
	var (
		ts           int64
		uncompressed int64
		data         []byte
	)
	err := r.read.QueryRowContext(ctx, `
		SELECT ts_created, uncompressed_bytes, data FROM captures WHERE id = ?`,
		id,
	).Scan(&ts, &uncompressed, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CaptureEntry{}, false, nil
	}
	if err != nil {
		return store.CaptureEntry{}, false, fmt.Errorf("get capture: %w", err)
	}
	return store.CaptureEntry{ID: id, Timestamp: time.Unix(ts, 0), Data: data, UncompressedBytes: uncompressed}, true, nil
}

func (r *captureRepository) Has(ctx context.Context, ids []string) (map[string]bool, error) {
	found := make(map[string]bool)
	for start := 0; start < len(ids); start += hasBatchSize {
		batch := ids[start:min(start+hasBatchSize, len(ids))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		rows, err := r.read.QueryContext(ctx, `SELECT id FROM captures WHERE id IN (`+placeholders+`)`, args...) // #nosec G202 -- values are bound via ? placeholders; the concatenated text is a literal or whitelist
		if err != nil {
			return nil, fmt.Errorf("has captures: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close() // #nosec G104 -- best-effort rows.Close before returning the real error
				return nil, fmt.Errorf("has captures: %w", err)
			}
			found[id] = true
		}
		err = rows.Err()
		rows.Close() // #nosec G104 -- best-effort rows.Close before returning the real error
		if err != nil {
			return nil, fmt.Errorf("has captures: %w", err)
		}
	}
	return found, nil
}

func (r *captureRepository) Delete(ctx context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	var compressed, uncompressed int64
	err := r.db.QueryRowContext(ctx, `
		DELETE FROM captures WHERE id = ?
		RETURNING compressed_bytes, uncompressed_bytes`,
		id,
	).Scan(&compressed, &uncompressed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete capture: %w", err)
	}
	// A deleted capture must not keep a stale pin.
	if _, err := r.db.ExecContext(ctx, `DELETE FROM pins WHERE capture_id = ?`, id); err != nil {
		return fmt.Errorf("delete capture pin: %w", err)
	}
	r.total.Compressed -= compressed
	r.total.Uncompressed -= uncompressed
	return nil
}

// pruneBatchRows bounds how many captures one Prune step deletes. Each step
// holds the repository lock, so a large prune (after captureBuffer is
// lowered) lets Put run between steps instead of waiting for all of it.
const pruneBatchRows = 64

func (r *captureRepository) Prune(ctx context.Context, maxBytes int64) error {
	if maxBytes <= 0 {
		return nil
	}
	for {
		done, err := r.pruneStep(ctx, maxBytes)
		if err != nil || done {
			return err
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("prune captures: %w", err)
		}
	}
}

// pruneStep deletes up to pruneBatchRows of the oldest written captures, as
// many as are needed to bring the total down to maxBytes. done is true once
// the total is within maxBytes or nothing is left to delete.
func (r *captureRepository) pruneStep(ctx context.Context, maxBytes int64) (done bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	excess := r.total.Compressed - maxBytes
	if excess <= 0 {
		return true, nil
	}

	// Walk from the oldest written capture, summing sizes until enough
	// would be freed. Pinned captures are excluded from the batch entirely:
	// pinning is the user's promise that a capture outlives size pressure.
	// rowid is insertion order.
	rows, err := r.db.QueryContext(ctx, `
		SELECT rowid, compressed_bytes, uncompressed_bytes
		FROM captures
		WHERE id NOT IN (SELECT capture_id FROM pins)
		ORDER BY rowid ASC LIMIT ?`,
		pruneBatchRows,
	)
	if err != nil {
		return false, fmt.Errorf("prune captures: %w", err)
	}
	var (
		rowids []any
		freed  store.CaptureSize
	)
	for freed.Compressed < excess && rows.Next() {
		var rowid, compressed, uncompressed int64
		if err := rows.Scan(&rowid, &compressed, &uncompressed); err != nil {
			rows.Close() // #nosec G104 -- best-effort rows.Close before returning the real error
			return false, fmt.Errorf("prune captures: %w", err)
		}
		rowids = append(rowids, rowid)
		freed.Compressed += compressed
		freed.Uncompressed += uncompressed
	}
	err = rows.Err()
	rows.Close() // #nosec G104 -- best-effort rows.Close before returning the real error
	if err != nil {
		return false, fmt.Errorf("prune captures: %w", err)
	}
	if len(rowids) == 0 {
		return true, nil
	}

	// Delete exactly the rows that were walked: a range delete by rowid
	// would also remove pinned captures sitting below the walked range and
	// corrupt the size accounting (fork extension).
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(rowids)), ",")
	if _, err := r.db.ExecContext(ctx,
		`DELETE FROM captures WHERE rowid IN (`+placeholders+`)`, // #nosec G202 -- rowids are integers collected from the walked batch, not user input
		rowids...,
	); err != nil {
		return false, fmt.Errorf("prune captures: %w", err)
	}
	r.total.Compressed -= freed.Compressed
	r.total.Uncompressed -= freed.Uncompressed
	return r.total.Compressed <= maxBytes, nil
}

func (r *captureRepository) Size() store.CaptureSize {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// Pin flags a capture to survive pruning. Pinning an unknown ID is recorded
// anyway: a pin that arrives just before its capture is stored must not be
// lost to a race (fork extension).
func (r *captureRepository) Pin(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO pins (capture_id, ts_pinned) VALUES (?, ?)
		ON CONFLICT(capture_id) DO NOTHING`,
		id, time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("pin capture: %w", err)
	}
	return nil
}

// Unpin clears a capture's pin flag. Unpinning an unpinned ID is not an
// error.
func (r *captureRepository) Unpin(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM pins WHERE capture_id = ?`, id)
	if err != nil {
		return fmt.Errorf("unpin capture: %w", err)
	}
	return nil
}

// PinnedIDs lists every flagged capture ID.
func (r *captureRepository) PinnedIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := r.read.QueryContext(ctx, `SELECT capture_id FROM pins`)
	if err != nil {
		return nil, fmt.Errorf("pinned captures: %w", err)
	}
	defer rows.Close()
	pinned := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("pinned captures: %w", err)
		}
		pinned[id] = true
	}
	return pinned, rows.Err()
}
