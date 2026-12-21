-- +goose Up
-- queue_ms is the server-side queue wait and cache_restore_ms the KV-cache
-- restore time before prefill. Only Gufo reports them; -1 means not
-- reported, the same convention store.TokenMetrics uses elsewhere.
ALTER TABLE activity ADD COLUMN queue_ms INTEGER NOT NULL DEFAULT -1;
ALTER TABLE activity ADD COLUMN cache_restore_ms INTEGER NOT NULL DEFAULT -1;

-- +goose Down
ALTER TABLE activity DROP COLUMN cache_restore_ms;
ALTER TABLE activity DROP COLUMN queue_ms;
