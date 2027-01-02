package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

// activityRepository implements store.ActivityRepository over the activity
// table. Writes go to db and queries to read.
type activityRepository struct {
	db   *sql.DB
	read *sql.DB
}

var _ store.ActivityRepository = (*activityRepository)(nil)

// Peer requests can be recorded under a short model name. Use the recorded
// peer ID to group those rows with requests that used the qualified name.
const activityModelID = `CASE WHEN peer_id != '' AND instr(model_id, peer_id || '/') != 1
	THEN peer_id || '/' || model_id ELSE model_id END`

// activityUnfinished is written like the condition of idx_activity_unfinished,
// which SQLite only uses for a query that repeats it.
const activityUnfinished = `task_status IN ('queued', 'running')`

const activityUncachedTokens = `MAX(input_tokens - MAX(cache_tokens, 0), 0)`

// Prefer reported phase times, then infer them from the reported rates.
// Use request duration as an estimate when only the token count is available.
const activityPrefillMs = `CASE
	WHEN ` + activityUncachedTokens + ` = 0 THEN 0
	WHEN prompt_ms > 0 THEN prompt_ms
	WHEN prompt_per_second > 0 THEN 1000.0 * ` + activityUncachedTokens + ` / prompt_per_second
	ELSE MAX(duration_ms, 0) END`
const activityDecodeMs = `CASE
	WHEN output_tokens <= 0 THEN 0
	WHEN decode_ms > 0 THEN decode_ms
	WHEN tokens_per_second > 0 THEN 1000.0 * output_tokens / tokens_per_second
	ELSE MAX(duration_ms, 0) END`

// The SQL for a field of a row's store.TaskResults, or 0.
var (
	activityCount      = activityResult("count")
	activityWidth      = activityResult("width")
	activityHeight     = activityResult("height")
	activitySteps      = activityResult("steps")
	activitySeconds    = activityResult("seconds")
	activityDimensions = activityResult("dimensions")
)

func activityResult(field string) string {
	return `CASE WHEN task_results_json = '' THEN 0 ELSE COALESCE(task_results_json ->> '` + field + `', 0) END`
}

// activitySortColumns maps the store's sortable keys onto SQL columns. Only
// these column names ever reach a query; TestActivity_SortColumnsCoverStoreKeys
// checks the map stays in step with store.ActivitySortKeys.
var activitySortColumns = map[string]string{
	"id":                "id",
	"time":              "ts_created",
	"model":             "model_id",
	"src":               "src",
	"task":              "task",
	"task_status":       "task_status",
	"count":             activityCount,
	"size":              "(" + activityWidth + ") * (" + activityHeight + ")",
	"seconds":           activitySeconds,
	"steps":             activitySteps,
	"dimensions":        activityDimensions,
	"req_path":          "req_path",
	"resp_status_code":  "resp_status_code",
	"resp_content_type": "resp_content_type",
	"cached":            "cache_tokens",
	"prompt":            "input_tokens",
	"generated":         "output_tokens",
	"drafted":           "draft_tokens",
	// Computed sort keys: the per-round columns sort by the true ratio
	// (count / rounds); rows without a reported round count (rounds <= 0)
	// sort as 0, the same value the UI shows as a dash.
	"draft_acc_per_round": "CASE WHEN draft_rounds > 0 THEN CAST(draft_acc_tokens AS REAL) / draft_rounds ELSE 0 END",
	"draft_per_round":     "CASE WHEN draft_rounds > 0 THEN CAST(draft_tokens AS REAL) / draft_rounds ELSE 0 END",
	"prompt_ms":           "prompt_ms",
	"decode_ms":           "decode_ms",
	"queue_ms":            "queue_ms",
	"cache_restore_ms":    "cache_restore_ms",
	"prompt_speed":        "prompt_per_second",
	"gen_speed":           "tokens_per_second",
	"duration":            "duration_ms",
}

// activityColumns are the columns written by activityValues and read, after id,
// by scanActivity. All three keep the same order.
const activityColumns = `ts_created, src, model_id, req_path, resp_content_type, resp_status_code,
	cache_tokens, draft_tokens, draft_acc_tokens, draft_rounds, input_tokens, output_tokens,
	prompt_ms, decode_ms, queue_ms, cache_restore_ms, prompt_per_second, tokens_per_second, duration_ms, error_msg, metadata_json,
	task, route, peer_id, reasoning_tokens, capture_id, task_status, task_results_json`

var activityPlaceholders = "(?" + strings.Repeat(", ?", strings.Count(activityColumns, ",")) + ")"

func activityValues(entry store.ActivityLogEntry) ([]any, error) {
	metadataJSON, err := marshalActivityMetadata(entry.Metadata)
	if err != nil {
		return nil, err
	}
	resultsJSON := ""
	if entry.TaskResults != nil {
		data, err := json.Marshal(entry.TaskResults)
		if err != nil {
			return nil, fmt.Errorf("marshal activity task results: %w", err)
		}
		resultsJSON = string(data)
	}
	return []any{
		entry.Timestamp.Unix(),
		entry.Src,
		entry.Model,
		entry.ReqPath,
		entry.RespContentType,
		entry.RespStatusCode,
		entry.Tokens.CachedTokens,
		entry.Tokens.DraftTokens,
		entry.Tokens.DraftAccTokens,
		entry.Tokens.DraftRounds,
		entry.Tokens.InputTokens,
		entry.Tokens.OutputTokens,
		entry.Tokens.PromptMs,
		entry.Tokens.DecodeMs,
		entry.Tokens.QueueMs,
		entry.Tokens.CacheRestoreMs,
		entry.Tokens.PromptPerSecond,
		entry.Tokens.TokensPerSecond,
		entry.DurationMs,
		entry.ErrorMsg,
		metadataJSON,
		entry.Task,
		entry.Route,
		entry.PeerID,
		entry.Tokens.ReasoningTokens,
		entry.CaptureID,
		entry.TaskStatus,
		resultsJSON,
	}, nil
}

func (r *activityRepository) Insert(ctx context.Context, entry store.ActivityLogEntry) (store.ActivityLogEntry, error) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}
	values, err := activityValues(entry)
	if err != nil {
		return store.ActivityLogEntry{}, err
	}
	res, err := r.db.ExecContext(ctx, `INSERT INTO activity (`+activityColumns+`) VALUES `+activityPlaceholders, values...)
	if err != nil {
		return store.ActivityLogEntry{}, fmt.Errorf("insert activity: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return store.ActivityLogEntry{}, fmt.Errorf("insert activity id: %w", err)
	}
	entry.ID = int(id)
	return entry, nil
}

func (r *activityRepository) Update(ctx context.Context, entry store.ActivityLogEntry) error {
	values, err := activityValues(entry)
	if err != nil {
		return err
	}
	if _, err := r.db.ExecContext(ctx,
		`UPDATE activity SET (`+activityColumns+`) = `+activityPlaceholders+` WHERE id = ?`,
		append(values, entry.ID)...,
	); err != nil {
		return fmt.Errorf("update activity: %w", err)
	}
	return nil
}

// interruptUnfinished ends the rows of tasks that were still going when
// llama-swap last stopped. Nothing is left to finish them.
func (r *activityRepository) interruptUnfinished(ctx context.Context) error {
	if _, err := r.db.ExecContext(ctx, `
		UPDATE activity SET task_status = 'interrupted', error_msg = 'llama-swap stopped before the task finished'
		WHERE `+activityUnfinished); err != nil {
		return fmt.Errorf("interrupt unfinished activity: %w", err)
	}
	return nil
}

func (r *activityRepository) List(ctx context.Context, query store.ActivityQuery) (store.ActivityPage, error) {
	query = query.WithDefaults()
	offset := (query.Page - 1) * query.Limit

	where, args := activityWhere(query.ActivityFilter)
	var total int
	if err := r.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM activity`+where, args...).Scan(&total); err != nil {
		return store.ActivityPage{}, fmt.Errorf("count activity: %w", err)
	}

	rows, err := r.read.QueryContext(ctx, `
		SELECT id, `+activityColumns+`
		FROM activity`+where+activityOrderBy(query)+`
		LIMIT ? OFFSET ?`,
		append(args, query.Limit, offset)...,
	)
	if err != nil {
		return store.ActivityPage{}, fmt.Errorf("list activity: %w", err)
	}
	defer rows.Close()

	entries := []store.ActivityLogEntry{}
	for rows.Next() {
		entry, err := scanActivity(rows)
		if err != nil {
			return store.ActivityPage{}, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return store.ActivityPage{}, fmt.Errorf("list activity rows: %w", err)
	}

	return store.ActivityPage{
		Data:       entries,
		Page:       query.Page,
		Limit:      query.Limit,
		Total:      total,
		TotalPages: store.TotalPages(total, query.Limit),
	}, nil
}

func (r *activityRepository) Stats(ctx context.Context, query store.ActivityStatsQuery) (store.ActivityStats, error) {
	filter := store.ActivityFilter{}
	if model := strings.TrimSpace(query.Model); model != "" {
		filter.Models = []string{model}
	}
	where, args := activityWhere(filter)
	row := r.read.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(CASE WHEN cache_tokens > 0 THEN cache_tokens ELSE 0 END), 0)
		FROM activity`+where, args...)

	var stats store.ActivityStats
	if err := row.Scan(&stats.TotalRequests, &stats.TotalInputTokens, &stats.TotalOutputTokens, &stats.TotalCacheTokens); err != nil {
		return store.ActivityStats{}, fmt.Errorf("activity stats: %w", err)
	}

	promptValues, genValues, err := r.speedValues(ctx, where, args)
	if err != nil {
		return store.ActivityStats{}, err
	}
	stats.PromptHistogram = store.NewHistogram(promptValues)
	stats.GenerationHistogram = store.NewHistogram(genValues)
	return stats, nil
}

func (r *activityRepository) Overview(ctx context.Context, filter store.ActivityFilter, bucket time.Duration) (store.ActivityOverview, error) {
	seconds := int64(bucket / time.Second)
	start, end := filter.Start.Unix(), filter.End.Unix()
	if seconds < 1 || filter.Start.IsZero() || filter.End.IsZero() || end < start {
		return store.ActivityOverview{}, fmt.Errorf("invalid activity overview window")
	}

	starts := activityBucketStarts(start, end, seconds, filter.BucketZone)
	overview := store.ActivityOverview{
		Start: start, End: end, BucketSeconds: seconds,
		Buckets: activityUsageBuckets(starts),
		Models:  []store.ActivityModelUsage{}, RecordedModels: []store.RecordedActivityModel{},
		TaskRequests: make(map[string][]int64),
	}
	queryStarts := starts
	hour := int64(time.Hour / time.Second)
	if seconds > hour && seconds%hour == 0 {
		queryStarts = activityBucketStarts(start, end, hour, filter.BucketZone)
		overview.HourlyTokens = activityUsageBuckets(queryStarts)
	}
	// The bucket bounds alone limit the scan to the window. Given the window
	// as WHERE terms too, SQLite uses those for the index range and reads the
	// whole window once per bucket.
	edges := append([]int64{max(queryStarts[0], start)}, queryStarts[1:]...)
	bounds, err := json.Marshal(append(edges, end+1))
	if err != nil {
		return store.ActivityOverview{}, err
	}

	unbounded := filter
	unbounded.Start, unbounded.End = time.Time{}, time.Time{}
	where, args := activityWhere(unbounded)
	rows, err := r.read.QueryContext(ctx, `
		WITH bounds AS (
			SELECT key AS bucket, value AS lo, LEAD(value) OVER (ORDER BY key) AS hi
			FROM json_each(?)
		), timed AS (
			SELECT bucket, (`+activityModelID+`) AS qualified_model,
			       task, task_status, MAX(duration_ms, 0) AS duration,
			       `+activityCount+` AS items, `+activitySeconds+` AS media_seconds,
			       resp_status_code, MAX(input_tokens, 0) AS input_count,
			       MAX(output_tokens, 0) AS output_count,
			       MAX(MIN(cache_tokens, input_tokens), 0) AS cached_count,
			       `+activityPrefillMs+` AS prefill_ms, `+activityDecodeMs+` AS generation_ms
			FROM bounds CROSS JOIN activity ON ts_created >= lo AND ts_created < hi`+where+`
		)
		SELECT bucket, qualified_model, task, COUNT(*), SUM(resp_status_code >= 400),
		       SUM(input_count), SUM(output_count), SUM(cached_count),
		       SUM(CASE WHEN prefill_ms > 0 THEN input_count - cached_count ELSE 0 END),
		       SUM(CASE WHEN generation_ms > 0 THEN output_count ELSE 0 END),
		       SUM(prefill_ms), SUM(generation_ms),
		       SUM(task_status = 'completed'), SUM(task_status IN ('failed', 'interrupted')),
		       SUM(CASE WHEN task_status = 'completed' THEN duration ELSE 0 END),
		       CAST(SUM(items) AS INTEGER), SUM(CASE WHEN items > 0 THEN duration ELSE 0 END),
		       SUM(media_seconds), SUM(CASE WHEN media_seconds > 0 THEN duration ELSE 0 END)
		FROM timed
		GROUP BY bucket, qualified_model, task`, append([]any{string(bounds)}, args...)...)
	if err != nil {
		return store.ActivityOverview{}, err
	}
	defer rows.Close()

	byModel := make(map[string]store.ActivityUsage)
	for rows.Next() {
		var bucketIndex int
		var model, task string
		var usage store.ActivityUsage
		if err := rows.Scan(&bucketIndex, &model, &task, &usage.Requests, &usage.HTTPError,
			&usage.InputTokens, &usage.OutputTokens, &usage.CacheTokens,
			&usage.TimedInputTokens, &usage.TimedOutputTokens, &usage.PromptMs, &usage.DecodeMs,
			&usage.Completed, &usage.Failed, &usage.CompletedMs, &usage.Items, &usage.ItemsMs,
			&usage.MediaSeconds, &usage.MediaMs); err != nil {
			return store.ActivityOverview{}, err
		}
		i := activityBucketIndex(starts, max(start, queryStarts[bucketIndex]))
		overview.Buckets[i].Add(usage)
		if overview.TaskRequests[task] == nil {
			overview.TaskRequests[task] = make([]int64, len(starts))
		}
		overview.TaskRequests[task][i] += usage.Requests
		if len(overview.HourlyTokens) > 0 {
			overview.HourlyTokens[bucketIndex].Add(usage)
		}
		total := byModel[model]
		total.Add(usage)
		byModel[model] = total
	}
	if err := rows.Err(); err != nil {
		return store.ActivityOverview{}, err
	}
	for model, usage := range byModel {
		overview.Models = append(overview.Models, store.ActivityModelUsage{Model: model, ActivityUsage: usage})
	}
	sort.Slice(overview.Models, func(i, j int) bool {
		return overview.Models[i].Model < overview.Models[j].Model
	})

	if overview.RecordedTasks, err = r.activityRecordedTasks(ctx, filter.ModelScope); err != nil {
		return store.ActivityOverview{}, err
	}
	if len(filter.Tasks) > 0 {
		if overview.Sizes, err = r.activityMediaSizes(ctx, filter); err != nil {
			return store.ActivityOverview{}, err
		}
	}
	overview.RecordedModels, err = r.activityRecordedModels(ctx)
	return overview, err
}

// activityTasksQuery lists the recorded tasks. Like activityRecordedModels it
// seeks from one distinct group of idx_activity_task_model_peer to the next, so
// the cost does not grow with the number of rows.
func activityTasksQuery(modelScope []string) (string, []any) {
	where, args := activityWhere(store.ActivityFilter{ModelScope: modelScope, Unfinished: true})
	return `
		WITH RECURSIVE groups(task, model_id, peer_id) AS (
			SELECT * FROM (SELECT task, model_id, peer_id FROM activity INDEXED BY idx_activity_task_model_peer
				ORDER BY task, model_id, peer_id LIMIT 1)
			UNION ALL
			SELECT a.task, a.model_id, a.peer_id FROM groups g JOIN activity a ON a.rowid = COALESCE(
				(SELECT rowid FROM activity INDEXED BY idx_activity_task_model_peer
				 WHERE task = g.task AND model_id = g.model_id AND peer_id > g.peer_id
				 ORDER BY peer_id LIMIT 1),
				(SELECT rowid FROM activity INDEXED BY idx_activity_task_model_peer
				 WHERE task = g.task AND model_id > g.model_id
				 ORDER BY model_id, peer_id LIMIT 1),
				(SELECT rowid FROM activity INDEXED BY idx_activity_task_model_peer
				 WHERE task > g.task
				 ORDER BY task, model_id, peer_id LIMIT 1))
		), finished AS (
			SELECT * FROM groups g WHERE EXISTS (
				SELECT 1 FROM activity a INDEXED BY idx_activity_task_model_peer
				WHERE a.task = g.task AND a.model_id = g.model_id AND a.peer_id = g.peer_id
				AND a.id NOT IN (SELECT id FROM activity WHERE ` + activityUnfinished + `))
		)
		SELECT DISTINCT task FROM finished` + where + ` ORDER BY task`, args
}

func (r *activityRepository) activityRecordedTasks(ctx context.Context, modelScope []string) ([]string, error) {
	query, args := activityTasksQuery(modelScope)
	rows, err := r.read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("recorded activity tasks: %w", err)
	}
	defer rows.Close()
	tasks := []string{}
	for rows.Next() {
		var task string
		if err := rows.Scan(&task); err != nil {
			return nil, fmt.Errorf("recorded activity tasks: %w", err)
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

const maxActivityMediaSizes = 6

func (r *activityRepository) activityMediaSizes(ctx context.Context, filter store.ActivityFilter) ([]store.ActivityMediaSize, error) {
	where, args := activityWhere(filter)
	rows, err := r.read.QueryContext(ctx, `
		SELECT CAST(`+activityWidth+` AS INTEGER) AS width,
		       CAST(`+activityHeight+` AS INTEGER) AS height,
		       CAST(SUM(MAX(`+activityCount+`, 1)) AS INTEGER) AS items
		FROM activity`+where+`
		GROUP BY 1, 2 HAVING width > 0 AND height > 0
		ORDER BY items DESC, width * height DESC, width DESC LIMIT ?`, append(args, maxActivityMediaSizes)...)
	if err != nil {
		return nil, fmt.Errorf("activity media sizes: %w", err)
	}
	defer rows.Close()
	var sizes []store.ActivityMediaSize
	for rows.Next() {
		var size store.ActivityMediaSize
		if err := rows.Scan(&size.Width, &size.Height, &size.Items); err != nil {
			return nil, fmt.Errorf("activity media sizes: %w", err)
		}
		sizes = append(sizes, size)
	}
	return sizes, rows.Err()
}

func activityUsageBuckets(starts []int64) []store.ActivityUsageBucket {
	buckets := make([]store.ActivityUsageBucket, len(starts))
	for i, start := range starts {
		buckets[i].Start = start
	}
	return buckets
}

func activityBucketStarts(start, end, seconds int64, zone *time.Location) []int64 {
	if zone == nil {
		zone = time.UTC
	}
	const day = int64(24 * time.Hour / time.Second)
	var starts []int64
	// Start before the window so its first partial bucket keeps its local boundary.
	cursor := start - seconds
	if seconds == day {
		cursor -= day
	}
	for cursor <= end {
		local := time.Unix(cursor, 0).In(zone)
		_, offset := local.Zone()
		wall := cursor + int64(offset)
		remainder := (wall%seconds + seconds) % seconds
		first, last := local.ZoneBounds()
		boundary := remainder == 0
		if !first.IsZero() && cursor == first.Unix() {
			// A clock change can split an hour, but only starts a new day if the date changed.
			previous := local.Add(-time.Second)
			boundary = seconds != day || previous.YearDay() != local.YearDay()
		}
		if boundary {
			if cursor <= start {
				starts = starts[:0]
			}
			starts = append(starts, cursor)
		}
		next := cursor + seconds - remainder
		if !last.IsZero() && last.Unix() > cursor {
			next = min(next, last.Unix())
		}
		cursor = next
	}
	return starts
}

func activityBucketIndex(starts []int64, timestamp int64) int {
	return sort.Search(len(starts), func(i int) bool { return starts[i] > timestamp }) - 1
}

func (r *activityRepository) activityRecordedModels(ctx context.Context) ([]store.RecordedActivityModel, error) {
	// Each step seeks idx_activity_model_peer to the next distinct pair: the
	// next peer of the same model, else the first pair of the next model. The
	// list then costs two index lookups per pair rather than a scan of every
	// row, which grows without bound in an on-disk store. A single row-value
	// comparison seeks on model_id alone and still reads each model's rows.
	catalog, err := r.read.QueryContext(ctx, `
		WITH RECURSIVE pairs(model_id, peer_id) AS (
			SELECT '', ''
			UNION ALL
			SELECT a.model_id, a.peer_id FROM pairs JOIN activity a ON a.rowid = COALESCE(
				(SELECT rowid FROM activity INDEXED BY idx_activity_model_peer
				 WHERE model_id = pairs.model_id AND peer_id > pairs.peer_id
				 ORDER BY peer_id LIMIT 1),
				(SELECT rowid FROM activity INDEXED BY idx_activity_model_peer
				 WHERE model_id > pairs.model_id
				 ORDER BY model_id, peer_id LIMIT 1))
		)
		SELECT (`+activityModelID+`) AS qualified_model, MAX(peer_id)
		FROM pairs WHERE model_id != '' GROUP BY qualified_model ORDER BY qualified_model`)
	if err != nil {
		return nil, err
	}
	defer catalog.Close()
	models := []store.RecordedActivityModel{}
	for catalog.Next() {
		var model store.RecordedActivityModel
		if err := catalog.Scan(&model.ID, &model.PeerID); err != nil {
			return nil, err
		}
		models = append(models, model)
	}
	return models, catalog.Err()
}

// speedValues reads both histogram source columns in a single scan. Zero
// values mean the speed was not reported and are excluded per column. No
// ORDER BY: store.NewHistogram sorts the values itself.
func (r *activityRepository) speedValues(ctx context.Context, where string, args []any) (prompt, gen []float64, err error) {
	filter := where
	if filter == "" {
		filter = ` WHERE prompt_per_second > 0 OR tokens_per_second > 0`
	} else {
		filter += ` AND (prompt_per_second > 0 OR tokens_per_second > 0)`
	}
	rows, err := r.read.QueryContext(ctx,
		`SELECT prompt_per_second, tokens_per_second FROM activity`+filter, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("activity histogram: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var promptValue, genValue float64
		if err := rows.Scan(&promptValue, &genValue); err != nil {
			return nil, nil, fmt.Errorf("activity histogram row: %w", err)
		}
		if promptValue > 0 {
			prompt = append(prompt, promptValue)
		}
		if genValue > 0 {
			gen = append(gen, genValue)
		}
	}
	return prompt, gen, rows.Err()
}

func (r *activityRepository) Prune(ctx context.Context, maxRows int) error {
	if maxRows <= 0 {
		return nil
	}
	// AUTOINCREMENT ids are monotonic and never reused, so the rows beyond
	// the newest maxRows are exactly those with id <= MAX(id) - maxRows.
	// One statement keeps the per-insert prune cheap; if ids ever become
	// sparse this retains fewer than maxRows rows, which is fine for a
	// bounded recent-activity cap. Unfinished rows stay until they have ended,
	// or there would be nothing left to update.
	if _, err := r.db.ExecContext(ctx,
		`DELETE FROM activity WHERE id <= (SELECT MAX(id) FROM activity) - ?
			AND id NOT IN (SELECT id FROM activity WHERE `+activityUnfinished+`)`, maxRows,
	); err != nil {
		return fmt.Errorf("prune activity: %w", err)
	}
	return nil
}

// activityOrderBy builds a safe ORDER BY clause from the query's sort key and
// direction. Unknown sort keys fall back to "id". A secondary "id" sort keeps
// pagination stable when the primary column has duplicate values.
func activityOrderBy(query store.ActivityQuery) string {
	column, ok := activitySortColumns[query.Sort]
	if !ok {
		column = "id"
	}
	direction := "DESC"
	if strings.EqualFold(query.Order, "asc") {
		direction = "ASC"
	}
	if column == "id" {
		return " ORDER BY id " + direction
	}
	return " ORDER BY " + column + " " + direction + ", id " + direction
}

// activityWhere builds a parameterized WHERE clause from a filter. It returns
// an empty string when nothing is filtered. Callers append further conditions
// with " AND ...", so the clause is always a single unparenthesized conjunction.
func activityWhere(filter store.ActivityFilter) (string, []any) {
	var conditions []string
	var args []any

	addModels := func(column string, values []string) {
		models := make([]string, 0, len(values))
		for _, model := range values {
			if model = strings.TrimSpace(model); model != "" {
				models = append(models, model)
			}
		}
		if len(models) == 0 {
			return
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(models)), ", ")
		conditions = append(conditions, column+" IN ("+placeholders+")")
		for _, model := range models {
			args = append(args, model)
		}
	}
	addModelsQualifiedOrRaw := func(values []string) {
		models := make([]string, 0, len(values))
		for _, model := range values {
			if model = strings.TrimSpace(model); model != "" {
				models = append(models, model)
			}
		}
		if len(models) == 0 {
			return
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(models)), ", ")
		conditions = append(conditions, "(model_id IN ("+placeholders+") OR ("+activityModelID+") IN ("+placeholders+"))")
		for _, model := range models {
			args = append(args, model, model)
		}
	}
	// ?model= may name a peer model by its qualified name while an older
	// row was recorded under the bare name, so match the raw and the
	// qualified form. ModelScope stays qualified-only.
	addModelsQualifiedOrRaw(filter.Models)
	addModels("("+activityModelID+")", filter.ModelScope)

	if !filter.Start.IsZero() {
		conditions = append(conditions, "ts_created >= ?")
		args = append(args, filter.Start.Unix())
	}
	if !filter.End.IsZero() {
		conditions = append(conditions, "ts_created <= ?")
		args = append(args, filter.End.Unix())
	}
	if filter.MinID > 0 {
		conditions = append(conditions, "id >= ?")
		args = append(args, filter.MinID)
	}
	if filter.MaxID > 0 {
		conditions = append(conditions, "id <= ?")
		args = append(args, filter.MaxID)
	}
	if filter.SrcPrefix != "" {
		// A bounded lexical range is a literal prefix match (SQL wildcard
		// characters remain data) and can use idx_activity_src_created_id.
		conditions = append(conditions, "src >= ? AND src < ?")
		args = append(args, filter.SrcPrefix, filter.SrcPrefix+"\U0010FFFF")
	}

	if len(filter.Tasks) > 0 {
		conditions = append(conditions, "task IN (?"+strings.Repeat(", ?", len(filter.Tasks)-1)+")")
		for _, task := range filter.Tasks {
			args = append(args, task)
		}
	}
	if !filter.Unfinished {
		conditions = append(conditions, "id NOT IN (SELECT id FROM activity WHERE "+activityUnfinished+")")
	}

	if len(conditions) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

func marshalActivityMetadata(metadata map[string]string) (string, error) {
	if len(metadata) == 0 {
		return "", nil
	}
	data, err := json.Marshal(metadata)
	if err != nil {
		return "", fmt.Errorf("marshal activity metadata: %w", err)
	}
	return string(data), nil
}

type activityScanner interface {
	Scan(dest ...any) error
}

func scanActivity(scanner activityScanner) (store.ActivityLogEntry, error) {
	var entry store.ActivityLogEntry
	var ts int64
	var metadataJSON, resultsJSON string
	if err := scanner.Scan(
		&entry.ID,
		&ts,
		&entry.Src,
		&entry.Model,
		&entry.ReqPath,
		&entry.RespContentType,
		&entry.RespStatusCode,
		&entry.Tokens.CachedTokens,
		&entry.Tokens.DraftTokens,
		&entry.Tokens.DraftAccTokens,
		&entry.Tokens.DraftRounds,
		&entry.Tokens.InputTokens,
		&entry.Tokens.OutputTokens,
		&entry.Tokens.PromptMs,
		&entry.Tokens.DecodeMs,
		&entry.Tokens.QueueMs,
		&entry.Tokens.CacheRestoreMs,
		&entry.Tokens.PromptPerSecond,
		&entry.Tokens.TokensPerSecond,
		&entry.DurationMs,
		&entry.ErrorMsg,
		&metadataJSON,
		&entry.Task,
		&entry.Route,
		&entry.PeerID,
		&entry.Tokens.ReasoningTokens,
		&entry.CaptureID,
		&entry.TaskStatus,
		&resultsJSON,
	); err != nil {
		return store.ActivityLogEntry{}, fmt.Errorf("scan activity: %w", err)
	}
	entry.Timestamp = time.Unix(ts, 0)
	// Show the qualified peer/model name, mirroring activityModelID, so a
	// row recorded under a bare name still names the model it served.
	if entry.PeerID != "" && !strings.HasPrefix(entry.Model, entry.PeerID+"/") {
		entry.Model = entry.PeerID + "/" + entry.Model
	}
	if metadataJSON != "" {
		if err := json.Unmarshal([]byte(metadataJSON), &entry.Metadata); err != nil {
			return store.ActivityLogEntry{}, fmt.Errorf("unmarshal activity metadata: %w", err)
		}
	}
	if resultsJSON != "" {
		results, err := store.UnmarshalTaskResults(entry.Task, []byte(resultsJSON))
		if err != nil {
			return store.ActivityLogEntry{}, fmt.Errorf("unmarshal activity task results: %w", err)
		}
		entry.TaskResults = results
	}
	return entry, nil
}
