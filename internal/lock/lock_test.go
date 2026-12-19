package lock

import (
	"context"
	"errors"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRepo(t *testing.T) store.KeyValueRepository {
	t.Helper()
	st, err := sqlite.New("", "")
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	return st.KeyValue()
}

func newState(t *testing.T, repo store.KeyValueRepository) *State {
	t.Helper()
	s, err := New(context.Background(), repo)
	require.NoError(t, err)
	return s
}

func TestLock_ModelAndGlobal(t *testing.T) {
	s := newState(t, newRepo(t))
	noop := func() {}
	require.NoError(t, s.Check("a"))

	require.NoError(t, s.Lock("a", noop))
	assert.ErrorIs(t, s.Check("a"), swaputil.ErrModelPaused)
	assert.NoError(t, s.Check("b"))

	require.NoError(t, s.Lock(All, noop))
	assert.ErrorIs(t, s.Check("b"), swaputil.ErrInferencePaused)

	require.NoError(t, s.Unlock(All))
	assert.ErrorIs(t, s.Check("a"), swaputil.ErrModelPaused, "a model lock outlives the global one")
	assert.NoError(t, s.Check("b"))

	require.NoError(t, s.Unlock("a"))
	assert.NoError(t, s.Check("a"))
}

func TestLock_UnloadRunsLocked(t *testing.T) {
	s := newState(t, newRepo(t))
	var during error
	require.NoError(t, s.Lock("a", func() { during = s.Check("a") }))
	assert.ErrorIs(t, during, swaputil.ErrModelPaused)
}

func TestLock_SavedAndLoaded(t *testing.T) {
	repo := newRepo(t)
	s := newState(t, repo)
	require.NoError(t, s.Lock("a", func() {}))
	require.NoError(t, s.Lock("b", func() {}))
	require.NoError(t, s.Unlock("b"))
	require.NoError(t, s.Lock(All, func() {}))

	want := Snapshot{Paused: true, Models: map[string]bool{"a": true}}
	assert.Equal(t, want, newState(t, repo).Snapshot())
}

func TestLock_MoveToKeepsLocks(t *testing.T) {
	oldRepo, target := newRepo(t), newRepo(t)
	require.NoError(t, newState(t, target).Lock("stale", func() {}))
	s := newState(t, oldRepo)
	require.NoError(t, s.Lock("a", func() {}))

	require.NoError(t, s.MoveTo(context.Background(), target))
	require.NoError(t, s.Lock("b", func() {}))

	assert.Equal(t, map[string]bool{"a": true, "b": true}, newState(t, target).Snapshot().Models)
	assert.Equal(t, map[string]bool{"a": true}, newState(t, oldRepo).Snapshot().Models)
}

type failingRepo struct{ store.KeyValueRepository }

func (failingRepo) Set(context.Context, string, any) error { return errors.New("disk full") }

func TestLock_FailedSaveChangesNothing(t *testing.T) {
	s := newState(t, failingRepo{newRepo(t)})
	err := s.Lock("a", func() { t.Error("unload ran after a failed save") })
	require.Error(t, err)
	assert.NoError(t, s.Check("a"))
}
