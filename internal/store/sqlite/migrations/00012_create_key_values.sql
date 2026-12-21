-- +goose Up
CREATE TABLE key_values (
    key   TEXT PRIMARY KEY,
    value BLOB NOT NULL
);

-- +goose Down
DROP TABLE key_values;
