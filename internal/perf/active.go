package perf

import (
	"context"
	"sync"

	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// activityCounter counts model processes that are starting, ready or
// stopping. It counts transitions rather than tracking processes by name, so
// an old and a new process with the same name during a config reload are
// both counted.
type activityCounter struct {
	mu     sync.Mutex
	count  int
	notify func(active bool)
}

func processStateActive(state string) bool {
	return state != "" && state != "stopped" && state != "shutdown"
}

func (a *activityCounter) observe(e swaputil.ProcessStateChangeEvent) {
	was, is := processStateActive(e.OldState), processStateActive(e.NewState)
	if was == is {
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if is {
		a.count++
	} else if a.count > 0 {
		a.count--
	}
	a.notify(a.count > 0)
}

// WatchProcesses keeps c's active state in sync with the model processes:
// active while any of them is starting, ready or stopping. It returns a
// function that stops watching.
func WatchProcesses(c *Controller) context.CancelFunc {
	counter := &activityCounter{notify: c.SetActive}
	return event.On(counter.observe)
}
