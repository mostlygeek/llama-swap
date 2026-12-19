// Package lock records which local models may not serve inference: all of
// them, or individual ones by real model ID (issue #1268).
package lock

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// All is the model ID that stands for every local model.
const All = ""

const (
	globalKey = "inference.pause.global"
	modelsKey = "inference.pause.models"
)

// State holds the locks and saves every change to a key/value repository. One
// State is shared by every Server a hot config reload creates, so a reload
// never drops a lock. Model IDs are real ones: callers resolve aliases,
// selectors and profiles first.
type State struct {
	// transition serializes changes and guards repo. Lock holds it until its
	// unload finishes, so an Unlock cannot return while that unload is still
	// stopping models a later request may need.
	transition sync.Mutex
	repo       store.KeyValueRepository

	mu     sync.RWMutex
	all    bool
	models map[string]bool
}

// Snapshot is a copy of the locks, in the form the UI reads.
type Snapshot struct {
	Paused bool            `json:"paused"`
	Models map[string]bool `json:"models"`
}

// New returns the locks saved in repo.
func New(ctx context.Context, repo store.KeyValueRepository) (*State, error) {
	s := &State{repo: repo, models: make(map[string]bool)}
	if _, err := repo.Get(ctx, globalKey, &s.all); err != nil {
		return nil, fmt.Errorf("load global lock: %w", err)
	}
	var models map[string]bool
	if _, err := repo.Get(ctx, modelsKey, &models); err != nil {
		return nil, fmt.Errorf("load model locks: %w", err)
	}
	for id, locked := range models {
		if locked {
			s.models[id] = true
		}
	}
	return s, nil
}

// Check returns an error when modelID is locked, by itself or by All.
func (s *State) Check(modelID string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.all {
		return swaputil.ErrInferencePaused
	}
	if s.models[modelID] {
		return fmt.Errorf("%w: %s", swaputil.ErrModelPaused, modelID)
	}
	return nil
}

// Snapshot returns a copy of the current locks.
func (s *State) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Snapshot{Paused: s.all, Models: maps.Clone(s.models)}
}

// Lock locks modelID, or every model for All, then calls unload. Check already
// refuses the model when unload runs. If the lock cannot be saved nothing
// changes and unload is not called.
func (s *State) Lock(modelID string, unload func()) error {
	s.transition.Lock()
	defer s.transition.Unlock()
	if err := s.set(modelID, true); err != nil {
		return err
	}
	unload()
	return nil
}

// Unlock removes the lock on modelID, or the global lock for All. Locks on
// individual models outlive the global one.
func (s *State) Unlock(modelID string) error {
	s.transition.Lock()
	defer s.transition.Unlock()
	return s.set(modelID, false)
}

// MoveTo saves the current locks to repo, replacing any it holds, and uses it
// from then on, even when that save fails. The previous repository is not used
// after MoveTo returns, so its store can be closed.
func (s *State) MoveTo(ctx context.Context, repo store.KeyValueRepository) error {
	s.transition.Lock()
	defer s.transition.Unlock()
	s.repo = repo
	current := s.Snapshot()
	return errors.Join(
		repo.Set(ctx, globalKey, current.Paused),
		repo.Set(ctx, modelsKey, current.Models),
	)
}

// set saves and then applies one change. The caller holds transition.
func (s *State) set(modelID string, locked bool) error {
	next := s.Snapshot()
	was := next.Paused
	key, value := globalKey, any(locked)
	if modelID == All {
		next.Paused = locked
	} else {
		was = next.Models[modelID]
		if locked {
			next.Models[modelID] = true
		} else {
			delete(next.Models, modelID)
		}
		key, value = modelsKey, next.Models
	}
	if err := s.repo.Set(context.Background(), key, value); err != nil {
		return err
	}

	s.mu.Lock()
	s.all, s.models = next.Paused, next.Models
	s.mu.Unlock()
	if was != locked {
		event.Emit(swaputil.InferencePausedEvent{Paused: locked, ModelID: modelID})
	}
	return nil
}
