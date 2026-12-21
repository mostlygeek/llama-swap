-- +goose Up
-- prompt_ms and decode_ms are the server-reported prefill and decode phase
-- durations (llama.cpp-style timings). -1 means not reported, the same
-- convention store.TokenMetrics uses for other unreported fields.
ALTER TABLE activity ADD COLUMN prompt_ms INTEGER NOT NULL DEFAULT -1;
ALTER TABLE activity ADD COLUMN decode_ms INTEGER NOT NULL DEFAULT -1;

-- +goose Down
ALTER TABLE activity DROP COLUMN decode_ms;
ALTER TABLE activity DROP COLUMN prompt_ms;
