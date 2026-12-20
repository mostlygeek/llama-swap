-- +goose Up
ALTER TABLE activity ADD COLUMN gpus_json TEXT NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE activity DROP COLUMN gpus_json;
