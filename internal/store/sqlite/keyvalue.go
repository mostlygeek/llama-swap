package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	json "encoding/json/v2"

	"github.com/mostlygeek/llama-swap/internal/store"
)

type keyValueRepository struct {
	db   *sql.DB
	read *sql.DB
}

var _ store.KeyValueRepository = (*keyValueRepository)(nil)

func (r *keyValueRepository) Get(ctx context.Context, key string, value any) (bool, error) {
	var data []byte
	err := r.read.QueryRowContext(ctx, `SELECT value FROM key_values WHERE key = ?`, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get key/value %q: %w", key, err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		return false, fmt.Errorf("decode key/value %q: %w", key, err)
	}
	return true, nil
}

func (r *keyValueRepository) Set(ctx context.Context, key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode key/value %q: %w", key, err)
	}
	_, err = r.db.ExecContext(ctx, `
		INSERT INTO key_values (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, data)
	if err != nil {
		return fmt.Errorf("set key/value %q: %w", key, err)
	}
	return nil
}

func (r *keyValueRepository) Delete(ctx context.Context, key string) error {
	if _, err := r.db.ExecContext(ctx, `DELETE FROM key_values WHERE key = ?`, key); err != nil {
		return fmt.Errorf("delete key/value %q: %w", key, err)
	}
	return nil
}
