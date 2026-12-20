// Package perf collects system and GPU performance metrics.
//
// Metrics come from monitors (package perf/monitor), each wrapping one data
// source such as gopsutil, nvidia-smi or the LACT daemon. A Controller runs
// the monitors chosen in performance.monitors (or picked by Auto), merges
// their readings per device and metric, and keeps an hour of history.
// Consumers such as the /metrics endpoint read it through Snapshot and
// History and transform the metrics into their own format.
package perf

import (
	"context"
	"time"
)

// Monitor is a source of metrics. A monitor implements Collector, Streamer,
// or both; the Controller prefers Stream when both are available. A monitor
// that holds resources between readings can implement io.Closer; the
// Controller closes it when it stops.
type Monitor interface {
	// Name is the monitor's `use` name, e.g. "nvidia-smi". It is used as the
	// Source of metrics that do not set one.
	Name() string

	// Every is how often the monitor is read, or for a Streamer the
	// requested interval. Zero uses performance.every.
	Every() time.Duration

	// RequiresActiveModel reports whether the monitor only runs while a
	// model is loaded, i.e. pauses while idle. Each monitor decides from
	// performance.disableIdlePause and its own settings.
	RequiresActiveModel() bool
}

// Collector is a Monitor that the Controller reads once per interval.
type Collector interface {
	Monitor

	// Collect takes one reading. An error means nothing could be read, for
	// example because the tool is missing. A device or field that is not
	// reported is left out of the result, never returned as 0.
	Collect(ctx context.Context) ([]Metric, error)
}

// Streamer is a Monitor that produces readings on its own, for example from a
// long-running child process.
type Streamer interface {
	Monitor

	// Stream calls emit with each reading until ctx is done or the stream
	// fails. every is the requested interval between readings. Stream
	// returns nil when ctx is done; any other return is a failure and the
	// Controller restarts it after a delay.
	Stream(ctx context.Context, every time.Duration, emit func([]Metric)) error
}

// Backfiller is a Monitor that can produce readings for the past, so the
// history is full from the start. Only simulated monitors such as
// testdata-smi implement it.
type Backfiller interface {
	Monitor

	// Backfill returns one reading per interval between from and to, oldest
	// first. Each metric's Time is when it was read; see NewMetricAt.
	Backfill(from, to time.Time, every time.Duration) [][]Metric
}

// Metric is one value read from a device.
type Metric interface {
	// Name identifies what was measured, e.g. MetricGPUTemp.
	Name() string

	// Device is what the value was read from.
	Device() Device

	Value() float64
	Unit() Unit

	// Source is the name of the monitor that produced the value.
	Source() string

	// Time is when the value was read.
	Time() time.Time
}

// DeviceKind groups devices for consumers.
type DeviceKind string

const (
	// DeviceSystem is the host as a whole: memory, swap and load average.
	DeviceSystem DeviceKind = "system"
	// DeviceCPU is one logical CPU core.
	DeviceCPU DeviceKind = "cpu"
	// DeviceNet is one network interface.
	DeviceNet DeviceKind = "net"
	// DeviceGPU is one GPU.
	DeviceGPU DeviceKind = "gpu"
)

// Device identifies what a metric was read from.
type Device struct {
	// HardwareID links an alternate OS identity to the primary monitor ID.
	HardwareID string `json:"-"`

	// VendorUUID is the vendor's own GPU UUID, e.g. nvidia-smi's
	// "GPU-1234...". It is kept even when ID uses a PCI address, so
	// consumers can still recognize the card by the identity its vendor
	// reports. See GPUUtilizationByUUID.
	VendorUUID string `json:"-"`

	Kind DeviceKind

	// ID is unique across all monitors and stable between readings. Two
	// monitors reporting the same physical device must use the same ID so
	// their metrics are merged. See GPUDeviceID.
	ID string

	// Index is the device's position as reported by its source, e.g. the
	// core number or the nvidia-smi GPU index. It is for display and is not
	// unique across monitors.
	Index int

	// Name is a human readable name, e.g. "NVIDIA GeForce RTX 4090".
	Name string
}

// Unit is the unit of a metric value.
type Unit string

const (
	UnitNone    Unit = ""
	UnitPercent Unit = "percent"
	UnitBytes   Unit = "bytes"
	UnitCelsius Unit = "celsius"
	UnitWatts   Unit = "watts"
)

// Metric names. System metrics use a DeviceSystem device unless noted.
const (
	MetricCPUUtil  = "cpu.util"  // percent, per DeviceCPU
	MetricMemTotal = "mem.total" // bytes
	MetricMemUsed  = "mem.used"  // bytes
	MetricMemFree  = "mem.free"  // bytes
	// MetricMemAvailable is memory that can be given to programs without
	// swapping: free memory plus cache the OS can reclaim.
	MetricMemAvailable = "mem.available" // bytes
	MetricSwapTotal    = "swap.total"
	MetricSwapUsed     = "swap.used"
	MetricLoad1        = "load.1m"
	MetricLoad5        = "load.5m"
	MetricLoad15       = "load.15m"
	MetricNetRecv      = "net.recv" // bytes since boot, per DeviceNet
	MetricNetSent      = "net.sent" // bytes since boot, per DeviceNet

	MetricGPUUtil       = "gpu.util"        // percent
	MetricGPUMemUsed    = "gpu.mem.used"    // bytes of dedicated VRAM, or unified memory used by the GPU
	MetricGPUMemTotal   = "gpu.mem.total"   // bytes
	MetricGPUTemp       = "gpu.temp"        // celsius, core / edge
	MetricGPUMemTemp    = "gpu.mem.temp"    // celsius, VRAM
	MetricGPUFan        = "gpu.fan"         // percent of max speed
	MetricGPUPower      = "gpu.power"       // watts
	MetricGPUPowerLimit = "gpu.power.limit" // watts
)

// NewMetric returns a Metric. The Controller sets its source to the
// reporting monitor's name and its time to when the reading arrived. Monitors
// with their own Metric type must set Source and Time themselves.
func NewMetric(name string, device Device, value float64, unit Unit) Metric {
	return &sample{name: name, device: device, value: value, unit: unit}
}

// NewMetricAt returns a Metric read at t. It is for readings that are not
// read now, such as backfilled ones.
func NewMetricAt(name string, device Device, value float64, unit Unit, t time.Time) Metric {
	return &sample{name: name, device: device, value: value, unit: unit, time: t}
}

type sample struct {
	name   string
	device Device
	value  float64
	unit   Unit
	source string
	time   time.Time
}

func (s *sample) Name() string    { return s.name }
func (s *sample) Device() Device  { return s.device }
func (s *sample) Value() float64  { return s.value }
func (s *sample) Unit() Unit      { return s.unit }
func (s *sample) Source() string  { return s.source }
func (s *sample) Time() time.Time { return s.time }

// stamp fills in the source and time of metrics made with NewMetric that do
// not have them yet. Other Metric implementations are returned unchanged.
func stamp(m Metric, source string, now time.Time) Metric {
	s, ok := m.(*sample)
	if !ok || (s.source != "" && !s.time.IsZero()) {
		return m
	}
	c := *s
	if c.source == "" {
		c.source = source
	}
	if c.time.IsZero() {
		c.time = now
	}
	return &c
}

// metricKey identifies a metric for merging: the same metric from the same
// device. GPU metrics use a full vendor UUID when available because monitors
// can report the same card under different device IDs.
type metricKey struct {
	device string
	name   string
}

func keyOf(m Metric) metricKey {
	device := m.Device()
	id := device.ID
	if device.Kind == DeviceGPU {
		uuid := canonicalGPUUUID(device.VendorUUID)
		if uuid == "" && hasUUIDPrefix(device.ID) {
			uuid = canonicalGPUUUID(device.ID)
		}
		if uuid != "" {
			id = uuid
		}
	}
	return metricKey{device: id, name: m.Name()}
}
