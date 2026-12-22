// Package lock records which local models may not serve inference: all of
// them, or individual ones by real model ID (issue #1268).
package lock

import (
	"context"
	"fmt"
	"sync"

	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// All is the model ID that stands for every local model.
const All = ""

const storeKey = "inference.locks"

// transition serializes changes. It is shared by every Locks because a hot
// config reload briefly runs two servers on one store. Lock holds it until its
// unload finishes, so an Unlock cannot return while that unload is still
// stopping models a later request may need.
var transition sync.Mutex

// Locks reads and writes the locks in a key/value repository. The repository
// is the only copy: caching it here would let one server miss a lock set
// through another during a reload. Model IDs are real ones: callers resolve
// aliases, selectors and profiles first.
type Locks struct {
	repo store.KeyValueRepository
}

// Snapshot is the set of locks, in the form it is stored and the UI reads.
type Snapshot struct {
	Paused bool            `json:"paused"`
	Models map[string]bool `json:"models"`
}

func New(repo store.KeyValueRepository) *Locks {
	return &Locks{repo: repo}
}

// Check returns an error when modelID is locked, by itself or by All, and when
// the locks cannot be read, so a lock is never silently ignored.
func (l *Locks) Check(modelID string) error {
	if l == nil {
		return nil
	}
	current, err := l.Snapshot()
	switch {
	case err != nil:
		return err
	case current.Paused:
		return swaputil.ErrInferencePaused
	case current.Models[modelID]:
		return fmt.Errorf("%w: %s", swaputil.ErrModelPaused, modelID)
	}
	return nil
}

// Snapshot returns the current locks.
func (l *Locks) Snapshot() (Snapshot, error) {
	if l == nil || l.repo == nil {
		return Snapshot{}, nil
	}
	var current Snapshot
	if _, err := l.repo.Get(context.Background(), storeKey, &current); err != nil {
		return Snapshot{}, fmt.Errorf("%w: %w", swaputil.ErrLocksUnreadable, err)
	}
	if current.Models == nil {
		current.Models = make(map[string]bool)
	}
	return current, nil
}

// Lock locks modelID, or every model for All, then calls unload. Check already
// refuses the model when unload runs. If the lock cannot be saved nothing
// changes and unload is not called.
func (l *Locks) Lock(modelID string, unload func()) error {
	if l == nil || l.repo == nil {
		return fmt.Errorf("locks unavailable")
	}
	transition.Lock()
	defer transition.Unlock()
	if err := l.set(modelID, true); err != nil {
		return err
	}
	unload()
	return nil
}

// Unlock removes the lock on modelID, or the global lock for All. Locks on
// individual models outlive the global one.
func (l *Locks) Unlock(modelID string) error {
	if l == nil || l.repo == nil {
		return fmt.Errorf("locks unavailable")
	}
	transition.Lock()
	defer transition.Unlock()
	return l.set(modelID, false)
}

// set saves one change. The caller holds transition.
func (l *Locks) set(modelID string, locked bool) error {
	current, err := l.Snapshot()
	if err != nil {
		return err
	}
	was := current.Paused
	if modelID == All {
		current.Paused = locked
	} else {
		was = current.Models[modelID]
		if locked {
			current.Models[modelID] = true
		} else {
			delete(current.Models, modelID)
		}
	}
	if was == locked {
		return nil
	}
	if err := l.repo.Set(context.Background(), storeKey, current); err != nil {
		return err
	}
	event.Emit(swaputil.InferencePausedEvent{Paused: locked, ModelID: modelID})
	return nil
}
