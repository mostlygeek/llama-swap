package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

// toolCallRepository stores and aggregates tool call observations (issue
// #30). Rows live in the activity database; retention is a plain row cap
// enforced at insert time, independent of activity pruning.
type toolCallRepository struct {
	db   *sql.DB
	read *sql.DB
}

var _ store.ToolCallRepository = (*toolCallRepository)(nil)

// Insert stores the records observed for one activity row and trims the table
// to maxRows afterwards. An empty slice is a no-op.
func (r *toolCallRepository) Insert(ctx context.Context, activityID int, ts time.Time, modelID string, records []store.ToolCallRecord, maxRows int) error {
	if len(records) == 0 {
		return nil
	}

	var sb strings.Builder
	sb.WriteString(`INSERT INTO tool_calls (activity_id, ts_created, model_id, tool_name, source, target, outcome, call_index) VALUES `)
	args := make([]any, 0, len(records)*8)
	for i, rec := range records {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString("(?, ?, ?, ?, ?, ?, ?, ?)")
		args = append(args,
			activityID,
			ts.Unix(),
			modelID,
			rec.ToolName,
			rec.Source,
			rec.Target,
			rec.Outcome,
			rec.CallIndex,
		)
	}

	if _, err := r.db.ExecContext(ctx, sb.String(), args...); err != nil {
		return fmt.Errorf("insert tool calls: %w", err)
	}
	return r.Prune(ctx, maxRows)
}

// Stats aggregates the matching observations into ranked lists of at most
// limit rows each.
func (r *toolCallRepository) Stats(ctx context.Context, query store.ToolCallQuery, limit int) (store.ToolCallStats, error) {
	where := " WHERE 1=1"
	args := []any{}
	if !query.After.IsZero() {
		where += " AND ts_created >= ?"
		args = append(args, query.After.Unix())
	}
	if !query.Before.IsZero() {
		where += " AND ts_created <= ?"
		args = append(args, query.Before.Unix())
	}
	if query.Model != "" {
		where += " AND model_id = ?"
		args = append(args, query.Model)
	}

	// No LIMIT inside the aggregate: totals must cover the whole window. The
	// ranked lists re-read with their own ORDER BY + LIMIT so a huge table
	// does not have to be fully sorted in Go.
	stats := store.ToolCallStats{
		ByTool:     []store.ToolUsage{},
		BySource:   []store.SourceUsage{},
		TopTargets: []store.TargetUsage{},
	}
	if err := r.read.QueryRowContext(ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN outcome = 'called' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN outcome = 'offered' THEN 1 ELSE 0 END), 0)
		FROM tool_calls`+where, args...,
	).Scan(&stats.TotalCalls, &stats.TotalOffered); err != nil {
		return store.ToolCallStats{}, fmt.Errorf("tool call totals: %w", err)
	}

	// Per-tool rows: called and offered counts together, so a tool that is
	// only ever offered still shows up.
	toolQuery := `
		SELECT tool_name, source,
			COALESCE(SUM(CASE WHEN outcome = 'called' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN outcome = 'offered' THEN 1 ELSE 0 END), 0),
			COALESCE(MAX(CASE WHEN outcome = 'called' THEN ts_created ELSE 0 END), 0)
		FROM tool_calls` + where + `
		GROUP BY tool_name, source
		ORDER BY 3 DESC, 4 DESC, tool_name`
	toolArgs := append([]any{}, args...)
	if limit > 0 {
		toolQuery += " LIMIT ?"
		toolArgs = append(toolArgs, limit)
	}
	rows, err := r.read.QueryContext(ctx, toolQuery, toolArgs...)
	if err != nil {
		return store.ToolCallStats{}, fmt.Errorf("tool call by_tool: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var u store.ToolUsage
		if err := rows.Scan(&u.Name, &u.Source, &u.Calls, &u.Offered, &u.LastTS); err != nil {
			return store.ToolCallStats{}, fmt.Errorf("scan tool usage: %w", err)
		}
		stats.ByTool = append(stats.ByTool, u)
	}
	if err := rows.Err(); err != nil {
		return store.ToolCallStats{}, fmt.Errorf("tool call by_tool rows: %w", err)
	}

	sourceQuery := `
		SELECT source,
			COALESCE(SUM(CASE WHEN outcome = 'called' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN outcome = 'offered' THEN 1 ELSE 0 END), 0)
		FROM tool_calls` + where + `
		GROUP BY source
		ORDER BY 2 DESC, source`
	sourceArgs := append([]any{}, args...)
	if limit > 0 {
		sourceQuery += " LIMIT ?"
		sourceArgs = append(sourceArgs, limit)
	}
	rows, err = r.read.QueryContext(ctx, sourceQuery, sourceArgs...)
	if err != nil {
		return store.ToolCallStats{}, fmt.Errorf("tool call by_source: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var u store.SourceUsage
		if err := rows.Scan(&u.Source, &u.Calls, &u.Offered); err != nil {
			return store.ToolCallStats{}, fmt.Errorf("scan source usage: %w", err)
		}
		stats.BySource = append(stats.BySource, u)
	}
	if err := rows.Err(); err != nil {
		return store.ToolCallStats{}, fmt.Errorf("tool call by_source rows: %w", err)
	}

	targetQuery := `
		SELECT target, COUNT(*) AS calls
		FROM tool_calls` + where + ` AND outcome = 'called' AND target != ''
		GROUP BY target
		ORDER BY calls DESC, target`
	targetArgs := append([]any{}, args...)
	if limit > 0 {
		targetQuery += " LIMIT ?"
		targetArgs = append(targetArgs, limit)
	}
	rows, err = r.read.QueryContext(ctx, targetQuery, targetArgs...)
	if err != nil {
		return store.ToolCallStats{}, fmt.Errorf("tool call top_targets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var u store.TargetUsage
		if err := rows.Scan(&u.Target, &u.Calls); err != nil {
			return store.ToolCallStats{}, fmt.Errorf("scan target usage: %w", err)
		}
		stats.TopTargets = append(stats.TopTargets, u)
	}
	if err := rows.Err(); err != nil {
		return store.ToolCallStats{}, fmt.Errorf("tool call top_targets rows: %w", err)
	}

	return stats, nil
}

// Prune deletes all but the newest maxRows rows.
func (r *toolCallRepository) Prune(ctx context.Context, maxRows int) error {
	if maxRows <= 0 {
		return nil
	}
	if _, err := r.db.ExecContext(ctx, `
		DELETE FROM tool_calls WHERE id < (
			SELECT id FROM tool_calls ORDER BY id DESC LIMIT 1 OFFSET ?
		)`, maxRows-1,
	); err != nil {
		return fmt.Errorf("prune tool calls: %w", err)
	}
	return nil
}
