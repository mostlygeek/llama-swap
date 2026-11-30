-- +goose Up
-- draft_rounds counts speculative decoding rounds. Only some servers report
-- it (e.g. TensorFold's speculative object); -1 means not reported, the same
-- convention store.TokenMetrics uses for other unreported fields.
ALTER TABLE activity ADD COLUMN draft_rounds INTEGER NOT NULL DEFAULT -1;

-- +goose Down
ALTER TABLE activity DROP COLUMN draft_rounds;
