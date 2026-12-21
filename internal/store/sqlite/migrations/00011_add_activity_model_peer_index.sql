-- +goose Up
-- Lets the recorded-models list step from one (model_id, peer_id) pair to
-- the next instead of reading every activity row.
CREATE INDEX idx_activity_model_peer ON activity (model_id, peer_id);

-- +goose Down
DROP INDEX idx_activity_model_peer;
