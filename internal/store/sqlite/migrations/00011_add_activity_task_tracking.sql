-- +goose Up
-- task_status is where the task is in its life, see hint.TaskStatus.
-- task_results_json is a flat JSON object of numbers that only apply to some
-- kinds of task, such as the size of an image. It is empty when there are none.
ALTER TABLE activity ADD COLUMN task_status TEXT NOT NULL DEFAULT '';
ALTER TABLE activity ADD COLUMN task_results_json TEXT NOT NULL DEFAULT '';

-- Until now every row was written after its request ended.
UPDATE activity SET task_status = CASE
    WHEN resp_status_code IN (101, 200) THEN 'completed'
    WHEN resp_status_code = 499 THEN 'cancelled'
    ELSE 'failed'
END WHERE resp_status_code > 0;

-- Queries leave out unfinished rows by ID. This index holds only those, so
-- looking them up does not read the table.
CREATE INDEX idx_activity_unfinished
    ON activity (id) WHERE task_status IN ('queued', 'running');

-- Lists the recorded tasks, optionally of some models, without reading the table.
CREATE INDEX idx_activity_task_model_peer ON activity (task, model_id, peer_id);

-- +goose Down
DROP INDEX idx_activity_task_model_peer;
DROP INDEX idx_activity_unfinished;
ALTER TABLE activity DROP COLUMN task_results_json;
ALTER TABLE activity DROP COLUMN task_status;
