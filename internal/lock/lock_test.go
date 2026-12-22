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

func TestLock_ModelAndGlobal(t *testing.T) {
	s := New(newRepo(t))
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
	s := New(newRepo(t))
	var during error
	require.NoError(t, s.Lock("a", func() { during = s.Check("a") }))
	assert.ErrorIs(t, during, swaputil.ErrModelPaused)
}

// TestLock_SharedThroughStore covers a reload, where two servers use one store.
func TestLock_SharedThroughStore(t *testing.T) {
	repo := newRepo(t)
	first, second := New(repo), New(repo)
	require.NoError(t, first.Lock("a", func() {}))
	require.NoError(t, second.Lock("b", func() {}))
	require.NoError(t, first.Unlock("b"))
	require.NoError(t, first.Lock(All, func() {}))

	got, err := second.Snapshot()
	require.NoError(t, err)
	assert.Equal(t, Snapshot{Paused: true, Models: map[string]bool{"a": true}}, got)
}

func TestLock_UnreadableStoreRefuses(t *testing.T) {
	st, err := sqlite.New("", "")
	require.NoError(t, err)
	l := New(st.KeyValue())
	require.NoError(t, st.Close())
	assert.ErrorIs(t, l.Check("a"), swaputil.ErrLocksUnreadable)
}

type failingRepo struct{ store.KeyValueRepository }

func (failingRepo) Set(context.Context, string, any) error { return errors.New("disk full") }

func TestLock_FailedSaveChangesNothing(t *testing.T) {
	s := New(failingRepo{newRepo(t)})
	err := s.Lock("a", func() { t.Error("unload ran after a failed save") })
	require.Error(t, err)
	assert.NoError(t, s.Check("a"))
}
