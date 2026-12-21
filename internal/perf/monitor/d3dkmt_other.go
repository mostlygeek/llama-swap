//go:build !windows

package monitor

import (
	"errors"

	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// NewD3dkmt fails on platforms other than Windows.
func NewD3dkmt(*logmon.Monitor) (perf.Monitor, error) {
	return nil, errors.New("d3dkmt is only available on Windows")
}
