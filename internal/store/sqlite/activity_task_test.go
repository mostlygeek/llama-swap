package sqlite

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listTasks(t *testing.T, st *Store, unfinished bool) []store.ActivityLogEntry {
	t.Helper()
	page, err := st.Activity().List(context.Background(), store.ActivityQuery{
		ActivityFilter: store.ActivityFilter{Unfinished: unfinished}, Order: "asc",
	})
	require.NoError(t, err)
	assert.Equal(t, len(page.Data), page.Total)
	return page.Data
}

func TestStore_ActivityUpdate(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()

	_, err = st.Activity().Insert(ctx, store.ActivityLogEntry{Model: "chat", TaskStatus: "completed"})
	require.NoError(t, err)
	row, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Model: "video", Task: "video_generation", TaskStatus: "queued"})
	require.NoError(t, err)

	for _, status := range []string{"queued", "running"} {
		row.TaskStatus = status
		require.NoError(t, st.Activity().Update(ctx, row))
		assert.Len(t, listTasks(t, st, false), 1, "a %s task is not listed", status)
		assert.Len(t, listTasks(t, st, true), 2)
	}

	row.TaskStatus = "completed"
	row.TaskResults = store.VideoResults{Width: 512, FPS: 23.976, Seconds: 1.04}
	row.DurationMs = 33338
	row.Tokens.QueueMs = 2
	row.Metadata = map[string]string{"a": "b"}
	require.NoError(t, st.Activity().Update(ctx, row))
	rows := listTasks(t, st, false)
	require.Len(t, rows, 2)
	assert.Equal(t, "chat", rows[0].Model, "other rows are left alone")
	assert.Empty(t, rows[0].TaskResults)
	rows[1].Timestamp = row.Timestamp // stored in seconds
	assert.Equal(t, row, rows[1])

	var width float64
	require.NoError(t, st.db.read.QueryRow(`SELECT task_results_json ->> 'width' FROM activity WHERE id = ?`, row.ID).Scan(&width))
	assert.EqualValues(t, 512, width)

	row.ID = 99
	require.NoError(t, st.Activity().Update(ctx, row), "a pruned row")
	assert.Len(t, listTasks(t, st, true), 2)
}

func TestStore_ActivityInterruptedOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activity.db")
	st, err := New(path, "")
	require.NoError(t, err)
	for _, status := range []string{"queued", "running", "completed", "failed", ""} {
		_, err := st.Activity().Insert(context.Background(), store.ActivityLogEntry{Model: "m", TaskStatus: status})
		require.NoError(t, err)
	}
	require.NoError(t, st.Close())

	st, err = New(path, "")
	require.NoError(t, err)
	defer st.Close()
	var got []string
	for _, row := range listTasks(t, st, false) {
		got = append(got, row.TaskStatus)
		assert.Equal(t, row.TaskStatus == "interrupted", row.ErrorMsg != "")
	}
	assert.Equal(t, []string{"interrupted", "interrupted", "completed", "failed", ""}, got)
}

func TestStore_ActivityTaskStatusBackfill(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()
	migrations, err := fs.Sub(migrationFS, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.db.write, migrations)
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, 10)
	require.NoError(t, err)
	want := map[int]string{0: "", 101: "completed", 200: "completed", 499: "cancelled", 404: "failed", 502: "failed"}
	for code := range want {
		_, err := st.db.write.Exec(`INSERT INTO activity (ts_created, model_id, resp_status_code) VALUES (1, 'm', ?)`, code)
		require.NoError(t, err)
	}
	_, err = provider.Up(ctx)
	require.NoError(t, err)
	rows := listTasks(t, st, false)
	assert.Len(t, rows, len(want))
	for _, row := range rows {
		assert.Equal(t, want[row.RespStatusCode], row.TaskStatus, "%d", row.RespStatusCode)
	}
}

func queryPlan(t *testing.T, st *Store, query string, args ...any) string {
	t.Helper()
	rows, err := st.db.read.Query("EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan += detail + "\n"
	}
	require.NoError(t, rows.Err())
	return plan
}

func TestStore_ActivityTaskQueriesUseIndexes(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	where, args := activityWhere(store.ActivityFilter{})
	plan := queryPlan(t, st, `SELECT COUNT(*) FROM activity`+where, args...)
	assert.Contains(t, plan, "idx_activity_unfinished")
	assert.Contains(t, plan, "SCAN activity USING COVERING INDEX", "counting rows does not read the table")

	query, args := activityTasksQuery([]string{"m"})
	plan = queryPlan(t, st, query, args...)
	// The one scan stops at its first row.
	assert.Equal(t, 1, strings.Count(plan, "SCAN activity USING COVERING INDEX"), plan)
	assert.Contains(t, plan, "SEARCH activity USING COVERING INDEX idx_activity_task_model_peer (task>?)")
}

func TestStore_ActivityRecordedTasks(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()
	tasks := func(scope ...string) []string {
		t.Helper()
		got, err := st.activity.activityRecordedTasks(ctx, scope)
		require.NoError(t, err)
		return got
	}
	assert.Empty(t, tasks())
	for _, row := range []store.ActivityLogEntry{
		{},
		{Task: "chat", Model: "a"}, {Task: "chat", Model: "a"}, {Task: "chat", Model: "b"}, {Task: "chat", Model: "b", PeerID: "p"},
		{Task: "embedding", Model: "b", PeerID: "p"}, {Task: "embedding", Model: "p/b", PeerID: "p"},
		{Task: "rerank", Model: "c", TaskStatus: "running"}, {Task: "rerank", Model: "c", TaskStatus: "completed"},
		{Task: "video_generation", Model: "a", TaskStatus: "running"},
	} {
		_, err := st.Activity().Insert(ctx, row)
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"", "chat", "embedding", "rerank"}, tasks())
	assert.Equal(t, []string{"chat"}, tasks("a"))
	assert.Equal(t, []string{"chat"}, tasks("b"))
	assert.Equal(t, []string{"chat", "embedding"}, tasks("p/b"))
	assert.Equal(t, []string{"chat", "rerank"}, tasks("a", "c"))
	assert.Empty(t, tasks("nothing"))
}

func TestStore_ActivityPruneKeepsUnfinished(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()
	job, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Model: "video", TaskStatus: "running"})
	require.NoError(t, err)
	for range 3 {
		_, err := st.Activity().Insert(ctx, store.ActivityLogEntry{Model: "m", TaskStatus: "completed"})
		require.NoError(t, err)
	}
	require.NoError(t, st.Activity().Prune(ctx, 1))
	assert.Len(t, listTasks(t, st, true), 2)

	job.TaskStatus = "completed"
	require.NoError(t, st.Activity().Update(ctx, job))
	assert.Len(t, listTasks(t, st, false), 2, "the finished job is listed")
	require.NoError(t, st.Activity().Prune(ctx, 1))
	assert.Len(t, listTasks(t, st, true), 1)
}

func TestStore_ActivityOverviewByTask(t *testing.T) {
	st, err := New("", "")
	require.NoError(t, err)
	defer st.Close()
	ctx := context.Background()
	for _, row := range []store.ActivityLogEntry{
		{Task: "chat", TaskStatus: "completed", DurationMs: 500, Tokens: store.TokenMetrics{OutputTokens: 7}},
		{Task: "image_generation", TaskStatus: "completed", DurationMs: 4000, TaskResults: store.ImageResults{Count: 2, Width: 512, Height: 512}},
		{Task: "image_edit", TaskStatus: "completed", DurationMs: 1000, TaskResults: store.ImageResults{Count: 1, Width: 512, Height: 320}},
		{Task: "image_edit", TaskStatus: "completed", DurationMs: 9000}, // reported nothing
		{Task: "image_generation", TaskStatus: "failed", DurationMs: 50, RespStatusCode: 500},
		{Task: "image_generation", TaskStatus: "cancelled", DurationMs: 60, RespStatusCode: 499},
		{Task: "image_generation", TaskStatus: "running"},
		{Task: "video_generation", TaskStatus: "completed", DurationMs: 30000, TaskResults: store.VideoResults{Width: 512, Height: 320, Seconds: 1.5}},
		{Task: "video_generation", TaskStatus: "interrupted", DurationMs: 700},
	} {
		row.Model, row.Timestamp = "m", time.Unix(4000, 0)
		_, err := st.Activity().Insert(ctx, row)
		require.NoError(t, err)
	}
	filter := store.ActivityFilter{Start: time.Unix(3600, 0), End: time.Unix(7000, 0)}
	recorded := []string{"chat", "image_edit", "image_generation", "video_generation"}
	usage := func(tasks ...string) (store.ActivityUsage, []store.ActivityMediaSize) {
		t.Helper()
		filter.Tasks = tasks
		overview, err := st.Activity().Overview(ctx, filter, time.Hour)
		require.NoError(t, err)
		assert.Equal(t, recorded, overview.RecordedTasks)
		require.Len(t, overview.Models, 1)
		assert.Equal(t, overview.Models[0].ActivityUsage, overview.Buckets[0].ActivityUsage)
		return overview.Models[0].ActivityUsage, overview.Sizes
	}

	images, sizes := usage("image_generation", "image_edit")
	assert.Equal(t, store.ActivityUsage{Requests: 5, HTTPError: 2, Completed: 3, Failed: 1, CompletedMs: 14000, Items: 3, ItemsMs: 5000}, images)
	assert.Equal(t, []store.ActivityMediaSize{{Width: 512, Height: 512, Items: 2}, {Width: 512, Height: 320, Items: 1}}, sizes)

	video, sizes := usage("video_generation")
	assert.Equal(t, store.ActivityUsage{Requests: 2, Completed: 1, Failed: 1, CompletedMs: 30000, MediaSeconds: 1.5, MediaMs: 30000}, video)
	assert.Equal(t, []store.ActivityMediaSize{{Width: 512, Height: 320, Items: 1}}, sizes)

	all, sizes := usage()
	assert.EqualValues(t, 8, all.Requests)
	assert.EqualValues(t, 7, all.OutputTokens)
	assert.Empty(t, sizes)

	// Buckets longer than an hour are put together from hourly ones.
	daily, err := st.Activity().Overview(ctx, store.ActivityFilter{Start: time.Unix(0, 0), End: time.Unix(86399, 0)}, 24*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, map[string][]int64{"chat": {1}, "image_generation": {3}, "image_edit": {2}, "video_generation": {2}}, daily.TaskRequests)
	daily, err = st.Activity().Overview(ctx, store.ActivityFilter{Start: time.Unix(0, 0), End: time.Unix(7199, 0)}, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, []int64{0, 1}, daily.TaskRequests["chat"])

	filter.Tasks = []string{"video_generation"}
	diagnostics, err := st.Activity().Diagnostics(ctx, filter, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, recorded, diagnostics.RecordedTasks)
	require.Len(t, diagnostics.Tasks, 1)
	assert.EqualValues(t, 2, diagnostics.Tasks[0].Requests)

	page, err := st.Activity().List(ctx, store.ActivityQuery{ActivityFilter: filter})
	require.NoError(t, err)
	assert.Equal(t, 2, page.Total)

	filter.Tasks = []string{"image_generation", "image_edit"}
	page, err = st.Activity().List(ctx, store.ActivityQuery{ActivityFilter: filter, Sort: "size", Order: "desc"})
	require.NoError(t, err)
	assert.Equal(t, 512, page.Data[0].TaskResults.(store.ImageResults).Height)
	assert.Equal(t, 320, page.Data[1].TaskResults.(store.ImageResults).Height)

	filter.ModelScope = []string{"other"}
	overview, err := st.Activity().Overview(ctx, filter, time.Hour)
	require.NoError(t, err)
	assert.Empty(t, overview.RecordedTasks)
}

func TestStore_ActivitySortByTaskResults(t *testing.T) {
	for key, rows := range map[string][2]store.ActivityLogEntry{
		"count":      {{Task: "embedding", TaskResults: store.EmbeddingResults{Count: 10}}, {Task: "image_edit", TaskResults: store.ImageResults{Count: 9}}},
		"size":       {{Task: "image_edit", TaskResults: store.ImageResults{Width: 30, Height: 40}}, {Task: "video_generation", TaskResults: store.VideoResults{Width: 50, Height: 20}}},
		"steps":      {{Task: "video_generation", TaskResults: store.VideoResults{Steps: 10}}, {Task: "image_generation", TaskResults: store.ImageResults{Steps: 9}}},
		"seconds":    {{Task: "video_generation", TaskResults: store.VideoResults{Seconds: 10.5}}, {Task: "video_generation", TaskResults: store.VideoResults{Seconds: 9}}},
		"dimensions": {{Task: "embedding", TaskResults: store.EmbeddingResults{Dimensions: 1024}}, {Task: "embedding", TaskResults: store.EmbeddingResults{Dimensions: 768}}},
	} {
		st, err := New("", "")
		require.NoError(t, err)
		defer st.Close()
		for _, row := range []store.ActivityLogEntry{rows[1], {Task: "chat"}, rows[0]} {
			_, err := st.Activity().Insert(context.Background(), row)
			require.NoError(t, err)
		}
		page, err := st.Activity().List(context.Background(), store.ActivityQuery{Sort: key, Order: "desc"})
		require.NoError(t, err)
		var got []store.TaskResults
		for _, row := range page.Data {
			got = append(got, row.TaskResults)
		}
		assert.Equal(t, []store.TaskResults{rows[0].TaskResults, rows[1].TaskResults, nil}, got, key)
	}
}
