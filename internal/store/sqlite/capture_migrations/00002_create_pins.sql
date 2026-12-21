-- +goose Up
-- Fork extension (upstream PR #1301-era UI): a pinned capture is a capture
-- the user flagged to survive pruning. Keyed by the capture's string ID;
-- the capture itself lives in the captures database.
CREATE TABLE pins (
    capture_id TEXT PRIMARY KEY,
    ts_pinned  INTEGER NOT NULL
);

-- +goose Down
DROP TABLE pins;
