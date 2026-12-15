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
		rows, err := r.read.QueryContext(ctx, `SELECT id FROM captures WHERE id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("has captures: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("has captures: %w", err)
			}
			found[id] = true
		}
		err = rows.Err()
		rows.Close()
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
	// would be freed. This reads only the rows that are about to be deleted.
	// rowid is insertion order.
	rows, err := r.db.QueryContext(ctx, `
		SELECT rowid, compressed_bytes, uncompressed_bytes
		FROM captures ORDER BY rowid ASC LIMIT ?`,
		pruneBatchRows,
	)
	if err != nil {
		return false, fmt.Errorf("prune captures: %w", err)
	}
	var (
		cutoff int64
		freed  store.CaptureSize
	)
	for freed.Compressed < excess && rows.Next() {
		var compressed, uncompressed int64
		if err := rows.Scan(&cutoff, &compressed, &uncompressed); err != nil {
			rows.Close()
			return false, fmt.Errorf("prune captures: %w", err)
		}
		freed.Compressed += compressed
		freed.Uncompressed += uncompressed
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, fmt.Errorf("prune captures: %w", err)
	}
	if cutoff == 0 {
		return true, nil
	}

	if _, err := r.db.ExecContext(ctx, `DELETE FROM captures WHERE rowid <= ?`, cutoff); err != nil {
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
