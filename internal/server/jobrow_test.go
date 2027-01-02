package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server/async"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jobRows returns the rows of background jobs, unfinished ones included.
func jobRows(t *testing.T, s *Server) (rows []ActivityLogEntry) {
	t.Helper()
	page, err := s.store.Activity().List(context.Background(), store.ActivityQuery{
		ActivityFilter: store.ActivityFilter{Unfinished: true, Models: []string{"video"}},
	})
	require.NoError(t, err)
	return page.Data
}

func waitForRow(t *testing.T, s *Server, status hint.TaskStatus) ActivityLogEntry {
	t.Helper()
	var row ActivityLogEntry
	require.Eventually(t, func() bool {
		rows := jobRows(t, s)
		if len(rows) != 1 {
			return false
		}
		row = rows[0]
		return row.TaskStatus == string(status)
	}, 5*time.Second, 20*time.Millisecond)
	return row
}

func TestServer_JobRowVideo(t *testing.T) {
	s, u := newVideoServer(t, 60)
	path := createVideo(t, s)

	row := waitForRow(t, s, hint.StatusRunning)
	assert.Equal(t, string(hint.TaskVideoGeneration), row.Task)
	assert.Equal(t, "/v1/videos", row.ReqPath)
	assert.Empty(t, row.TaskResults, "nothing was made yet")
	assert.Empty(t, metricsEntries(t, s.metrics), "a running job is not listed")

	u.set("completed")
	done := waitForRow(t, s, hint.StatusCompleted)
	assert.Equal(t, row.ID, done.ID)
	assert.Equal(t, store.VideoResults{Width: 480, Height: 320, Seconds: 1.04, Steps: 50}, done.TaskResults)
	assert.Greater(t, done.DurationMs, 1000, "the whole job is timed")
	assert.Equal(t, -1, done.Tokens.QueueMs)
	assert.Len(t, metricsEntries(t, s.metrics), 1)

	require.Equal(t, http.StatusOK, videoCall(s, "GET", path+"/content", "").Code)
	require.Equal(t, http.StatusOK, videoCall(s, "DELETE", path, "").Code)
	assert.Equal(t, []ActivityLogEntry{done}, jobRows(t, s), "a completed job stays completed")
}

// A client that polls faster than llama-swap ends the job before its next poll.
func TestServer_JobRowClientReadsStatusFirst(t *testing.T) {
	s, u := newVideoServer(t, 60)
	path := createVideo(t, s)
	u.set("completed")
	require.Equal(t, http.StatusOK, videoCall(s, "GET", path, "").Code)
	rows := jobRows(t, s)
	require.Len(t, rows, 1)
	assert.Equal(t, string(hint.StatusCompleted), rows[0].TaskStatus)
	assert.Equal(t, 50, rows[0].TaskResults.(store.VideoResults).Steps)
}

func TestServer_JobRowSdcpp(t *testing.T) {
	s, u := newSdcppServer(t, 60)
	u.status.Store("completed")
	require.Equal(t, http.StatusOK, videoCall(s, "GET", sdcppJobPath, "").Code)
	row := jobRows(t, s)[0]
	assert.Equal(t, string(hint.StatusCompleted), row.TaskStatus)
	assert.Equal(t, http.StatusAccepted, row.RespStatusCode)
	assert.Empty(t, row.ErrorMsg)
	assert.Equal(t, store.VideoResults{Frames: 25, FPS: 24, Seconds: 1.04}, row.TaskResults)
	assert.Equal(t, 40, row.Tokens.QueueMs)
	assert.GreaterOrEqual(t, row.DurationMs, 33338, "timed by the server")
}

func TestServer_JobRowCancelled(t *testing.T) {
	t.Run("by the client", func(t *testing.T) {
		s, _ := newVideoServer(t, 60)
		require.Equal(t, http.StatusOK, videoCall(s, "DELETE", createVideo(t, s), "").Code)
		assert.Empty(t, waitForRow(t, s, hint.StatusCancelled).ErrorMsg)
	})
	t.Run("on the Activity page", func(t *testing.T) {
		s, _ := newVideoServer(t, 60)
		createVideo(t, s)
		require.Less(t, videoCall(s, "POST", "/api/inflight/"+inflightVideo(s).ID+"/cancel", "").Code, 300)
		waitForRow(t, s, hint.StatusCancelled)
	})
	t.Run("gone before the server answers", func(t *testing.T) {
		s, u := newVideoServer(t, 60)
		path := createVideo(t, s)
		u.onDelete = func() {
			u.gone.Store(true)
			assert.Eventually(t, func() bool { return len(metricsEntries(t, s.metrics)) == 1 }, 5*time.Second, 20*time.Millisecond)
		}
		require.Equal(t, http.StatusOK, videoCall(s, "DELETE", path, "").Code)
		assert.Empty(t, waitForRow(t, s, hint.StatusCancelled).ErrorMsg)
	})
	t.Run("refused", func(t *testing.T) {
		s, u := newVideoServer(t, 60)
		path := createVideo(t, s)
		u.refuseDelete.Store(true)
		require.Equal(t, http.StatusInternalServerError, videoCall(s, "DELETE", path, "").Code)
		u.gone.Store(true)
		waitForRow(t, s, hint.StatusInterrupted)
	})
	t.Run("a server that takes its time", func(t *testing.T) {
		s, u := newSdcppServer(t, 60)
		require.Equal(t, http.StatusOK, videoCall(s, "POST", sdcppJobPath+"/cancel", "").Code)
		assert.Equal(t, string(hint.StatusQueued), jobRows(t, s)[0].TaskStatus)
		u.status.Store("cancelled")
		assert.Empty(t, waitForRow(t, s, hint.StatusCancelled).ErrorMsg)
	})
}

func TestServer_JobRowFailed(t *testing.T) {
	s, u := newSdcppServer(t, 60)
	u.status.Store("failed")
	row := waitForRow(t, s, hint.StatusFailed)
	assert.Equal(t, "out of memory", row.ErrorMsg)
	assert.Empty(t, row.TaskResults)
}

func TestServer_JobRowInterrupted(t *testing.T) {
	for name, stop := range map[string]func(*Server){
		"unload":   func(s *Server) { s.local.Unload(time.Second, "video") },
		"shutdown": func(s *Server) { assert.NoError(t, s.Shutdown(3*time.Second)) },
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newVideoServer(t, 60)
			createVideo(t, s)
			stop(s)
			if name == "shutdown" {
				assert.Equal(t, string(hint.StatusInterrupted), jobRows(t, s)[0].TaskStatus, "saved before Shutdown returns")
			}
			assert.NotEmpty(t, waitForRow(t, s, hint.StatusInterrupted).ErrorMsg)
		})
	}
}

// Nothing follows a job that was created through /upstream.
func TestServer_JobRowNotForUpstream(t *testing.T) {
	s, _ := newVideoServer(t, 60)
	require.Equal(t, http.StatusOK, videoCall(s, "POST", "/upstream/video/v1/videos", `{"prompt":"x"}`).Code)
	assert.Empty(t, jobRows(t, s))
}

func TestServer_JobRowRefusedCreate(t *testing.T) {
	s, u := newVideoServer(t, 60)
	key := "secret"
	u.key.Store(&key)
	require.Equal(t, http.StatusUnauthorized, videoCall(s, "POST", "/v1/videos", `{"model":"video","prompt":"x"}`).Code)
	rows := metricsEntries(t, s.metrics)
	require.Len(t, rows, 1)
	assert.Equal(t, string(hint.StatusFailed), rows[0].TaskStatus)
	assert.Equal(t, string(hint.TaskVideoGeneration), rows[0].Task)
}

func TestServer_ResponseTaskStatus(t *testing.T) {
	for code, want := range map[int]hint.TaskStatus{
		101: hint.StatusCompleted, 200: hint.StatusCompleted, 499: hint.StatusCancelled, 404: hint.StatusFailed, 502: hint.StatusFailed,
	} {
		assert.Equal(t, want, responseTaskStatus(code), "%d", code)
	}
}

func TestServer_JobRowDownloadedBeforeStatus(t *testing.T) {
	s, u := newVideoServer(t, 60)
	path := createVideo(t, s)
	u.set("completed")
	require.Equal(t, http.StatusOK, videoCall(s, "GET", path+"/content", "").Code)
	rows := jobRows(t, s)
	require.Len(t, rows, 1)
	assert.Equal(t, string(hint.StatusCompleted), rows[0].TaskStatus)
	assert.Equal(t, store.VideoResults{Width: 480, Height: 320, Seconds: 1.04, Steps: 50}, rows[0].TaskResults)
}

// The job can end while the server still has to answer the cancel request.
func TestServer_JobRowCancelRefusedLate(t *testing.T) {
	for want, end := range map[hint.TaskStatus]func(*jobRow){
		hint.StatusFailed: func(row *jobRow) {
			row.observe(async.Status{State: async.Failed}, []byte(`{"status":"failed","error":{"message":"out of memory"}}`))
		},
		hint.StatusInterrupted: (*jobRow).close,
	} {
		mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
		row := &jobRow{mm: mm, task: hint.TaskVideoGeneration, start: time.Now()}
		row.jobCreated()
		_, ok := row.insert(ActivityLogEntry{Model: "video"})
		require.True(t, ok)

		row.setCancelled(true)
		end(row)
		got := metricsEntries(t, mm)[0]
		assert.Equal(t, string(hint.StatusCancelled), got.TaskStatus)
		assert.Empty(t, got.ErrorMsg)

		row.setCancelled(false)
		got = metricsEntries(t, mm)[0]
		assert.Equal(t, string(want), got.TaskStatus)
		assert.NotEmpty(t, got.ErrorMsg)
	}
}

func TestServer_JobRowTruncatedCreate(t *testing.T) {
	s, u := newVideoServer(t, 60)
	u.truncate.Store(true)
	// ReverseProxy reports a truncated body only when it runs in a real server.
	front := httptest.NewServer(s)
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/videos", "application/json", strings.NewReader(`{"model":"video","prompt":"x"}`))
	require.NoError(t, err)
	prefix, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Len(t, prefix, 20)
	assert.NotEmpty(t, waitForRow(t, s, hint.StatusFailed).ErrorMsg)
}
