// monitor-test reads the performance monitors once and prints what each one
// reports, to check which monitors work on a machine.
//
//	go run ./cmd/monitor-test                    # auto detected monitors
//	go run ./cmd/monitor-test -use rocm-smi,lactd
//	go run ./cmd/monitor-test -stream -t 5s      # merged snapshot every 5s
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/perf/monitor"
)

func main() {
	use := flag.String("use", "", "comma separated monitors to run (default: auto detect). One of: "+strings.Join(config.MonitorNames(), ", "))
	stream := flag.Bool("stream", false, "keep running and print the merged snapshot every interval")
	interval := flag.Duration("t", config.MinPerformanceEvery, "interval for -stream (minimum 5s)")
	flag.Parse()

	l := logmon.New()
	l.SetLogLevel(logmon.LevelDebug)

	monitors := perf.Auto()
	if *use != "" {
		monitors = nil
		for _, name := range strings.Split(*use, ",") {
			mc, err := config.NewMonitorConfig(strings.TrimSpace(name))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			monitors = append(monitors, mc)
		}
	}

	if !*stream {
		for _, mc := range monitors {
			readOnce(mc, l)
		}
		return
	}

	conf := config.PerformanceConfig{Every: max(*interval, config.MinPerformanceEvery)}
	if *use != "" {
		// Leave Monitors empty otherwise, so the Controller auto detects
		// them itself and merges and prunes the way llama-swap does: the
		// first auto detected monitor wins, a listed one is overridden.
		conf.Monitors = monitors
	}
	c, err := perf.NewController(conf, monitor.New, l)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	c.Start()
	defer c.Stop()

	ticker := time.NewTicker(conf.Every)
	defer ticker.Stop()
	for range ticker.C {
		metrics, _ := c.Snapshot(context.Background())
		fmt.Printf("=== %s\n", time.Now().Format("15:04:05"))
		printMetrics(metrics)
	}
}

// readOnce takes one reading from a monitor and prints it.
func readOnce(mc config.MonitorConfig, l *logmon.Monitor) {
	fmt.Printf("=== %s\n", mc.Use)
	m, err := monitor.New(config.PerformanceConfig{}, mc, l)
	if err != nil {
		fmt.Printf("  error: %v\n", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var metrics []perf.Metric
	switch mon := m.(type) {
	case perf.Streamer:
		// Streams such as nvidia-smi emit after each GPU's line, so stop once
		// a report adds no device: the first round has then been seen.
		err = mon.Stream(ctx, time.Second, func(got []perf.Metric) {
			if metrics != nil && deviceCount(got) <= deviceCount(metrics) {
				cancel()
			}
			metrics = got
		})
		if metrics == nil && err == nil {
			err = ctx.Err()
		}
	case perf.Collector:
		metrics, err = mon.Collect(ctx)
	}
	if err != nil {
		fmt.Printf("  error: %v\n", err)
		return
	}
	printMetrics(metrics)
}

func deviceCount(metrics []perf.Metric) int {
	ids := make(map[string]struct{})
	for _, m := range metrics {
		ids[m.Device().ID] = struct{}{}
	}
	return len(ids)
}

func printMetrics(metrics []perf.Metric) {
	device := ""
	for _, m := range metrics {
		d := m.Device()
		if d.ID != device {
			device = d.ID
			fmt.Printf("  [%s] %s\n", d.ID, d.Name)
		}
		line := fmt.Sprintf("    %-14s %s", m.Name(), formatValue(m.Value(), m.Unit()))
		if m.Source() != "" {
			line += "  (" + m.Source() + ")"
		}
		fmt.Println(line)
	}
}

func formatValue(v float64, unit perf.Unit) string {
	switch unit {
	case perf.UnitBytes:
		return fmt.Sprintf("%.0f MiB", v/(1024*1024))
	case perf.UnitPercent:
		return fmt.Sprintf("%.1f%%", v)
	case perf.UnitCelsius:
		return fmt.Sprintf("%.1f°C", v)
	case perf.UnitWatts:
		return fmt.Sprintf("%.1f W", v)
	case perf.UnitMBPerSec:
		return fmt.Sprintf("%.1f MB/s", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}
