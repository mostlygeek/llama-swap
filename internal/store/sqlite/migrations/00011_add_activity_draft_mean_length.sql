-- +goose Up
-- Speculative-decode mean lengths reported by upstreams (1CatRT
-- metrics.speculative_decoding.mean_draft_length / mean_accept_length).
-- -1 means the upstream did not report them.
ALTER TABLE activity ADD COLUMN draft_mean_length REAL NOT NULL DEFAULT -1;
ALTER TABLE activity ADD COLUMN draft_acc_mean_length REAL NOT NULL DEFAULT -1;

-- +goose Down
ALTER TABLE activity DROP COLUMN draft_acc_mean_length;
ALTER TABLE activity DROP COLUMN draft_mean_length;