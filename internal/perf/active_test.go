package perf

import (
	"testing"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
)

func TestPerf_ActivityCounter(t *testing.T) {
	var got []bool
	a := &activityCounter{notify: func(active bool) { got = append(got, active) }}
	ev := func(old, new string) {
		a.observe(swaputil.ProcessStateChangeEvent{ProcessName: "m", OldState: old, NewState: new})
	}

	ev("stopped", "starting") // 1 active
	ev("starting", "ready")   // no change
	ev("stopped", "starting") // 2 active, e.g. same name during a reload
	ev("ready", "stopping")   // no change
	ev("stopping", "stopped") // 1 active
	ev("starting", "stopped") // 0 active, failed start
	ev("stopped", "shutdown") // no change
	ev("ready", "shutdown")   // never below 0

	assert.Equal(t, []bool{true, true, true, false, false}, got)
}
