// perftool runs llama-swap's performance monitors outside llama-swap and
// prints the merged readings, for debugging and testing monitors.
//
//	go run ./cmd/perftool                          # auto detected monitors, every 5s
//	go run ./cmd/perftool -every 10s
//	go run ./cmd/perftool -count 3                 # print 3 snapshots and exit
//	go run ./cmd/perftool -config config.yaml      # the config's performance section
//
// Logs go to stderr and stats to stdout.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/perf/monitor"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "perftool:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	conf, count, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}

	log := logmon.NewWriter(stderr)
	log.SetLogLevel(logmon.LevelDebug)

	// in auto mode the Controller detects the monitors itself, so it can
	// prune the ones it does not need
	auto := len(conf.Monitors) == 0
	c, err := perf.NewController(conf, monitor.New, log)
	if err != nil {
		return err
	}
	c.Start()
	defer c.Stop()

	if auto {
		fmt.Fprintln(stdout, "monitors (auto detected, unneeded ones are pruned after a few readings):")
	} else {
		fmt.Fprintln(stdout, "monitors:")
	}
	monitors, _ := c.Monitors()
	printMonitors(stdout, monitors)
	// there are no models here, so run monitors that need an active model too
	c.SetActive(true)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ticker := time.NewTicker(conf.Every)
	defer ticker.Stop()
	for printed := 0; count == 0 || printed < count; printed++ {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			metrics, err := c.Snapshot(ctx)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "\n=== %s\n", now.Format("15:04:05"))
			if auto {
				monitors, learning := c.Monitors()
				printStatus(stdout, monitors, learning)
			}
			printMetrics(stdout, metrics)
		}
	}
	return nil
}

// parseFlags returns the performance config to run: the defaults with
// -every, or the performance section of -config, and the number of snapshots
// to print (0 for no limit). -config cannot be combined with -every.
func parseFlags(args []string, stderr io.Writer) (config.PerformanceConfig, int, error) {
	fs := flag.NewFlagSet("perftool", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "llama-swap config file; runs its performance section. Cannot be combined with other flags.")
	every := fs.Duration("every", config.MinPerformanceEvery, "how often to read the monitors and print stats (minimum 5s)")
	count := fs.Int("count", 0, "print this many snapshots and exit; 0 runs until interrupted")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: perftool [-every duration | -config file] [-count n]")
		fmt.Fprintln(stderr, "Runs llama-swap's performance monitors and prints the merged stats.")
		fmt.Fprintln(stderr, "With no flags it uses the auto detected monitors every 5s.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return config.PerformanceConfig{}, 0, err
	}
	if fs.NArg() > 0 {
		return config.PerformanceConfig{}, 0, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *count < 0 {
		return config.PerformanceConfig{}, 0, errors.New("-count cannot be negative")
	}

	if *configPath == "" {
		conf := config.PerformanceConfig{Every: *every}
		return conf, *count, conf.Validate()
	}

	var others []string
	fs.Visit(func(f *flag.Flag) {
		if f.Name != "config" && f.Name != "count" {
			others = append(others, "-"+f.Name)
		}
	})
	if len(others) > 0 {
		return config.PerformanceConfig{}, 0, fmt.Errorf("-config cannot be combined with %s; set them in the config file", strings.Join(others, ", "))
	}

	cfg, err := config.LoadConfig(*configPath)
	if err != nil {
		return config.PerformanceConfig{}, 0, fmt.Errorf("loading %s: %w", *configPath, err)
	}
	if cfg.Performance.Disabled {
		return config.PerformanceConfig{}, 0, errors.New("performance.disabled is true in the config")
	}
	return cfg.Performance, *count, nil
}

// printMonitors prints each monitor with the interval, and whether it pauses
// while idle, as decided from the config.
func printMonitors(w io.Writer, monitors []perf.MonitorStatus) {
	for _, m := range monitors {
		line := fmt.Sprintf("  %-12s every %s", m.Name, m.Every)
		if m.RequiresActiveModel {
			line += ", pauses while idle (ignored: perftool runs as if a model is active)"
		}
		fmt.Fprintln(w, line)
	}
}

// printStatus prints which auto detected monitors run and which were
// pruned.
func printStatus(w io.Writer, monitors []perf.MonitorStatus, learning bool) {
	var running, pruned []string
	for _, m := range monitors {
		if m.Pruned {
			pruned = append(pruned, m.Name)
		} else {
			running = append(running, m.Name)
		}
	}
	line := "  running: " + strings.Join(running, ", ")
	if len(pruned) > 0 {
		line += "; pruned: " + strings.Join(pruned, ", ")
	}
	if learning {
		line += " (learning which monitors are needed)"
	}
	fmt.Fprintln(w, line)
}

// printMetrics prints metrics grouped by device, in a stable order.
func printMetrics(w io.Writer, metrics []perf.Metric) {
	if len(metrics) == 0 {
		fmt.Fprintln(w, "  (no readings yet)")
		return
	}
	sorted := append([]perf.Metric(nil), metrics...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i].Device(), sorted[j].Device()
		if a.Kind != b.Kind {
			return kindOrder(a.Kind) < kindOrder(b.Kind)
		}
		if a.Index != b.Index {
			return a.Index < b.Index
		}
		return a.ID < b.ID
	})

	device := ""
	for _, m := range sorted {
		d := m.Device()
		if d.ID != device {
			device = d.ID
			fmt.Fprintf(w, "  [%s] %s\n", d.ID, d.Name)
		}
		fmt.Fprintf(w, "    %-14s %-12s %s\n", m.Name(), formatValue(m.Value(), m.Unit()), m.Source())
	}
}

func kindOrder(k perf.DeviceKind) int {
	switch k {
	case perf.DeviceSystem:
		return 0
	case perf.DeviceCPU:
		return 1
	case perf.DeviceNet:
		return 2
	case perf.DeviceGPU:
		return 3
	}
	return 4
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
