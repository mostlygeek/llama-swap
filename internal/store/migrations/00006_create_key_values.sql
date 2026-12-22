-- +goose Up
-- Fork (upstream #1521): key/value table backing lock.Locks and future
-- persisted settings.
CREATE TABLE key_values (
    key   TEXT PRIMARY KEY,
    value BLOB
);

-- +goose Down
DROP TABLE key_values;
