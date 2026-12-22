-- +goose Up
-- Tool call observations (issue #30): one row per offered tool definition or
-- executed tool call, extracted inline while the request is recorded. The
-- table has its own retention (ToolStatsMaxRows enforced at insert time) and
-- is NOT coupled to activity pruning.
CREATE TABLE tool_calls (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    activity_id INTEGER NOT NULL,
    ts_created INTEGER NOT NULL,
    model_id TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT 'local',
    target TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT 'called',
    call_index INTEGER NOT NULL DEFAULT -1
);
CREATE INDEX idx_tool_calls_ts ON tool_calls (ts_created DESC);
CREATE INDEX idx_tool_calls_name_ts ON tool_calls (tool_name, ts_created DESC);
CREATE INDEX idx_tool_calls_activity ON tool_calls (activity_id);

-- +goose Down
DROP TABLE tool_calls;
