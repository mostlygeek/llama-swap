//go:build !linux

package monitor

import (
	"context"
	"errors"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// Dmon reads PCIe rx/tx throughput from `nvidia-smi dmon -s t`. The dmon
// subcommand and its `-s t` PCIe counters are not available on this
// platform, so the monitor fails here instead of running.
type Dmon struct{ schedule }

var _ perf.Streamer = (*Dmon)(nil)

func NewDmon(config.DmonSettings) *Dmon { return &Dmon{} }

func (d *Dmon) Name() string { return config.MonitorDmon }

func (d *Dmon) Stream(context.Context, time.Duration, func([]perf.Metric)) error {
	return errors.New("dmon is only available on Linux")
}
