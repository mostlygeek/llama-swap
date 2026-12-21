package monitor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/require"
)

// byName indexes metrics of a single device by name, failing on duplicates.
func byName(t *testing.T, metrics []perf.Metric) map[string]float64 {
	t.Helper()
	out := make(map[string]float64)
	for _, m := range metrics {
		_, dup := out[m.Name()]
		require.False(t, dup, "duplicate metric %s", m.Name())
		out[m.Name()] = m.Value()
	}
	return out
}

// byDevice groups metrics by device ID.
func byDevice(metrics []perf.Metric) map[string][]perf.Metric {
	out := make(map[string][]perf.Metric)
	for _, m := range metrics {
		out[m.Device().ID] = append(out[m.Device().ID], m)
	}
	return out
}

// readFixture returns the contents of a file under testdata/, which holds
// real monitor output from several machines, see testdata/README.md.
func readFixture(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", path))
	require.NoError(t, err)
	return string(b)
}
