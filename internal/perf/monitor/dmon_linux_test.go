//go:build linux

package monitor

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDmon_ParseLine(t *testing.T) {
	// a data line: idx rx tx
	index, rx, tx, ok := ParseDmonLine("    0    6511     741")
	assert.True(t, ok)
	assert.Equal(t, 0, index)
	assert.InDelta(t, 6511.0, rx, 0.001)
	assert.InDelta(t, 741.0, tx, 0.001)

	// second GPU
	index, rx, tx, ok = ParseDmonLine("    1       0       0")
	assert.True(t, ok)
	assert.Equal(t, 1, index)
	assert.InDelta(t, 0.0, rx, 0.001)
	assert.InDelta(t, 0.0, tx, 0.001)

	// header lines are not data
	_, _, _, ok = ParseDmonLine("# gpu   rxpci   txpci")
	assert.False(t, ok)
	_, _, _, ok = ParseDmonLine("# Idx     MB/s    MB/s")
	assert.False(t, ok)

	// unsupported / missing values are not data
	_, _, _, ok = ParseDmonLine("    0  [Not Supported]  [Not Supported]")
	assert.False(t, ok)
	_, _, _, ok = ParseDmonLine("    0  -  -")
	assert.False(t, ok)

	// truncated line
	_, _, _, ok = ParseDmonLine("    0  123")
	assert.False(t, ok)
}

func TestDmon_ParseRealCapture(t *testing.T) {
	// real captures from a dual Tesla V100-PCIE-32GB box (driver 580.196.07),
	// see testdata/nvidia-smi/v100-32gb/ and testdata/README.md
	dmonBytes, err := os.ReadFile(filepath.Join("testdata", "nvidia-smi", "v100-32gb", "dmon.txt"))
	require.NoError(t, err)
	var dataLines int
	for _, line := range strings.Split(string(dmonBytes), "\n") {
		if _, _, _, ok := ParseDmonLine(line); ok {
			dataLines++
		}
	}
	// three intervals of two GPUs, all idle at 0 MB/s
	assert.Equal(t, 6, dataLines)

	linksBytes, err := os.ReadFile(filepath.Join("testdata", "nvidia-smi", "v100-32gb", "links.csv"))
	require.NoError(t, err)
	links, err := ParseDmonLinks(string(linksBytes))
	require.NoError(t, err)
	require.Len(t, links, 2)
	l0, ok := links[0]
	require.True(t, ok)
	assert.Equal(t, 3, l0.gen)
	assert.Equal(t, 8, l0.width)
	assert.Equal(t, 8000.0, PcieLineRateMBPerSec(l0.gen, l0.width))
}

func TestDmon_ParseLinks(t *testing.T) {
	out := `0, Tesla V100-PCIE-32GB, GPU-abc123, 00000000:17:00.0, 3, 8
1, Tesla V100-PCIE-32GB, GPU-def456, 00000000:31:00.0, 3, 8
`
	links, err := ParseDmonLinks(out)
	assert.NoError(t, err)
	assert.Len(t, links, 2)

	l0 := links[0]
	assert.Equal(t, "GPU-abc123", l0.uuid)
	assert.Equal(t, "00000000:17:00.0", l0.busID)
	assert.Equal(t, "Tesla V100-PCIE-32GB", l0.name)
	assert.Equal(t, 3, l0.gen)
	assert.Equal(t, 8, l0.width)
	// Gen3 x8 raw line rate: 8 GT/s * 8 lanes / 8 = 8000 MB/s
	assert.InDelta(t, 8000.0, l0.limitMB, 0.001)

	// unreported link fields get no ceiling
	links, err = ParseDmonLinks("0, Some GPU, GPU-x, 0000:01:00.0, [N/A], [N/A]\n")
	assert.NoError(t, err)
	assert.InDelta(t, 0.0, links[0].limitMB, 0.001)

	// malformed lines are an error
	_, err = ParseDmonLinks("not enough fields\n")
	assert.Error(t, err)
}

func TestDmon_PcieLineRateMBPerSec(t *testing.T) {
	// raw line rate, no encoding or protocol efficiency factor
	assert.InDelta(t, 8000.0, PcieLineRateMBPerSec(3, 8), 0.001)   // Gen3 x8, the rig
	assert.InDelta(t, 16000.0, PcieLineRateMBPerSec(3, 16), 0.001) // Gen3 x16
	assert.InDelta(t, 32000.0, PcieLineRateMBPerSec(4, 16), 0.001) // Gen4 x16
	assert.InDelta(t, 64000.0, PcieLineRateMBPerSec(5, 16), 0.001) // Gen5 x16
	assert.InDelta(t, 0.0, PcieLineRateMBPerSec(99, 16), 0.001)    // unknown generation
}

// TestDmon_StreamReportsEveryGPU runs Stream against a fake nvidia-smi and
// checks that, once both GPUs have been read, every report carries every
// GPU. The controller replaces a monitor's previous report with each emit, so
// a report carrying only one GPU would drop the others (the bug where only
// the last GPU showed activity).
func TestDmon_StreamReportsEveryGPU(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name, content string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o755))
		return p
	}
	writeFile("links.csv", "0, Tesla V100-PCIE-32GB, GPU-aaa, 00000000:01:00.0, 3, 8\n1, Tesla V100-PCIE-32GB, GPU-bbb, 00000000:02:00.0, 3, 8\n")
	writeFile("dmon.txt", "# gpu  rxpci  txpci \n# Idx   MB/s   MB/s \n    0      100      200 \n    1      300      400 \n")
	bin := writeFile("nvidia-smi", "#!/bin/sh\ncase \"$1\" in\n--query-gpu*) cat \""+dir+"/links.csv\" ;;\ndmon) cat \""+dir+"/dmon.txt\" ;;\nesac\n")

	d := NewDmon(config.DmonSettings{Path: bin})
	var reports [][]perf.Metric
	// the fake dmon output is finite, so Stream returns once it is exhausted
	_ = d.Stream(context.Background(), time.Second, func(m []perf.Metric) {
		reports = append(reports, m)
	})
	require.NotEmpty(t, reports)

	ids := func(ms []perf.Metric) []string {
		var out []string
		for _, m := range ms {
			out = append(out, m.Device().ID)
		}
		return out
	}
	// the last report must carry both GPUs, merged by their PCI address
	last := reports[len(reports)-1]
	lastIDs := ids(last)
	assert.Contains(t, lastIDs, "pci:0000:01:00.0")
	assert.Contains(t, lastIDs, "pci:0000:02:00.0")

	// each GPU also reports its negotiated link, so the UI can show
	// "Gen3 x8" without guessing it back from the line rate
	byDev := byDevice(last)
	for dev, want := range map[string]map[string]float64{
		"pci:0000:01:00.0": {perf.MetricGPUPcieRx: 100, perf.MetricGPUPcieTx: 200, perf.MetricGPUPcieLimit: 8000, perf.MetricGPUPcieGen: 3, perf.MetricGPUPcieWidth: 8},
		"pci:0000:02:00.0": {perf.MetricGPUPcieRx: 300, perf.MetricGPUPcieTx: 400, perf.MetricGPUPcieLimit: 8000, perf.MetricGPUPcieGen: 3, perf.MetricGPUPcieWidth: 8},
	} {
		got := byName(t, byDev[dev])
		assert.Len(t, got, len(want), dev)
		for name, value := range want {
			assert.InDelta(t, value, got[name], 0.001, "%s %s", dev, name)
		}
	}
}

// TestDmon_UnsupportedSampleEmpties checks that a driver printing "- -" for
// every GPU still produces reports: an empty one after two intervals, so the
// controller marks the monitor attempted and auto-pruning is not blocked.
func TestDmon_UnsupportedSampleEmpties(t *testing.T) {
	dir := t.TempDir()
	links := filepath.Join(dir, "links.csv")
	require.NoError(t, os.WriteFile(links, []byte("0, Tesla V100-PCIE-32GB, GPU-aaa, 00000000:01:00.0, 3, 8\n"), 0o644))
	// the fake prints one unsupported line per second, like a real dmon -d
	// loop, so the scanner wakes every interval and the two-interval trigger
	// can fire while the stream is still alive.
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"--query-gpu*) cat " + strconv.Quote(links) + " ;;\n" +
		"dmon) echo \"# gpu  rxpci  txpci \"; echo \"# Idx   MB/s   MB/s \"; " +
		"for i in 1 2 3 4; do echo \"    0  -  -\"; sleep 1; done ;;\n" +
		"esac\n"
	bin := filepath.Join(dir, "nvidia-smi")
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))

	d := NewDmon(config.DmonSettings{Path: bin})
	var reports [][]perf.Metric
	// every=1s: after two intervals without a supported sample the trigger
	// fires and Stream emits an empty report.
	_ = d.Stream(context.Background(), time.Second, func(m []perf.Metric) {
		reports = append(reports, m)
	})
	require.NotEmpty(t, reports)
	// the last report is empty: the monitor ran, it has nothing to show
	assert.Empty(t, reports[len(reports)-1])
}

// TestDmon_UnknownIndexReadsLinksOnce checks that a GPU dmon reports but the
// link query omits does not start a query on every dmon line. The nvidia-smi
// monitor re-reads its bus-ID map once when a new GPU appears and otherwise
// leaves an unknown index alone; the dmon monitor must match that: an index a
// re-read still omits falls back to the dmon: device ID instead of being
// retried per line.
func TestDmon_UnknownIndexReadsLinksOnce(t *testing.T) {
	dir := t.TempDir()
	// the link map never includes index 1, and dmon reports both GPUs
	linksPath := filepath.Join(dir, "links.csv")
	require.NoError(t, os.WriteFile(linksPath, []byte("0, Tesla V100-PCIE-32GB, GPU-aaa, 00000000:01:00.0, 3, 8\n"), 0o644))
	dmonPath := filepath.Join(dir, "dmon.txt")
	require.NoError(t, os.WriteFile(dmonPath, []byte("# gpu  rxpci  txpci \n# Idx   MB/s   MB/s \n    0      100      200 \n    1      300      400 \n    0      110      210 \n    1      310      410 \n"), 0o644))
	// count how many times --query-gpu is invoked
	countPath := filepath.Join(dir, "count")
	require.NoError(t, os.WriteFile(countPath, []byte("0"), 0o644))
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"--query-gpu*)\n" +
		"  n=$(cat " + strconv.Quote(countPath) + ")\n" +
		"  echo $((n+1)) > " + strconv.Quote(countPath) + "\n" +
		"  cat " + strconv.Quote(linksPath) + " ;;\n" +
		"dmon) cat " + strconv.Quote(dmonPath) + " ;;\n" +
		"esac\n"
	bin := filepath.Join(dir, "nvidia-smi")
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))

	d := NewDmon(config.DmonSettings{Path: bin})
	var reports [][]perf.Metric
	_ = d.Stream(context.Background(), time.Second, func(m []perf.Metric) {
		reports = append(reports, m)
	})
	require.NotEmpty(t, reports)

	// startup query + exactly one lookup for the unknown index: the
	// throttle must suppress the repeats, so four dmon lines must not
	// produce three queries (one per unknown line).
	countBytes, err := os.ReadFile(countPath)
	require.NoError(t, err)
	queries, err := strconv.Atoi(strings.TrimSpace(string(countBytes)))
	require.NoError(t, err)
	assert.Equal(t, 2, queries, "link query ran %d times for 4 dmon lines", queries)

	// index 1 still reports, under the dmon: fallback ID, not dropped
	var sawIdx1 bool
	for _, m := range reports[len(reports)-1] {
		if m.Device().Index == 1 {
			sawIdx1 = true
		}
	}
	assert.True(t, sawIdx1, "GPU 1 must still report under its fallback ID")
}
