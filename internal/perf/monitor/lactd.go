package monitor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// Lactd reads GPU stats from the LACT daemon's unix socket
// (https://github.com/ilya-zlobintsev/LACT). LACT supports AMD, NVIDIA and
// Intel GPUs.
type Lactd struct {
	schedule
	socket string
}

var _ perf.Collector = (*Lactd)(nil)

func NewLactd(s config.LactdSettings) *Lactd {
	return &Lactd{socket: s.Socket}
}

func (l *Lactd) Name() string { return config.MonitorLactd }

func (l *Lactd) Collect(ctx context.Context) ([]perf.Metric, error) {
	socket := l.socket
	if socket == "" {
		socket = perf.FindLactSocket()
	}
	if socket == "" {
		return nil, errors.New("LACT daemon socket not found")
	}

	var d net.Dialer
	dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := d.DialContext(dialCtx, "unix", socket)
	if err != nil {
		return nil, fmt.Errorf("cannot connect to LACT socket: %w", err)
	}
	defer conn.Close()
	// DialContext stops watching ctx once connected. Interrupt a pending
	// read on idle pause, reload or shutdown without waiting for the deadline.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	client := lactClient{conn: conn, reader: bufio.NewReader(conn)}
	devices, err := client.listDevices()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("LACT list_devices: %w", err)
	}

	if len(devices) == 0 {
		return nil, errors.New("LACT reports no GPUs")
	}

	// keep the GPUs that could be read; fail only when none could
	var out []perf.Metric
	var lastErr error
	for i, d := range devices {
		stats, err := client.deviceStats(d.ID)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			lastErr = err
			continue
		}
		out = append(out, lactMetrics(i, d, stats)...)
	}
	if len(out) == 0 && lastErr != nil {
		return nil, fmt.Errorf("LACT device_stats: %w", lastErr)
	}
	return out, nil
}

type lactRequest struct {
	Command string `json:"command"`
	Args    any    `json:"args,omitempty"`
}

type lactResponse struct {
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
}

type lactDevice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type lactDeviceStats struct {
	Fan struct {
		PwmCurrent *uint8 `json:"pwm_current"`
	} `json:"fan"`
	Vram struct {
		Total *uint64 `json:"total"`
		Used  *uint64 `json:"used"`
	} `json:"vram"`
	Power struct {
		Average    *float64 `json:"average"`
		Current    *float64 `json:"current"`
		CapCurrent *float64 `json:"cap_current"`
	} `json:"power"`
	Temps       map[string]lactTemp `json:"temps"`
	BusyPercent *uint8              `json:"busy_percent"`
}

type lactTemp struct {
	Current *float64 `json:"current"`
}

type lactClient struct {
	conn   net.Conn
	reader *bufio.Reader
}

func (c lactClient) send(req lactRequest) (json.RawMessage, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := c.conn.Write(append(data, '\n')); err != nil {
		return nil, err
	}
	line, err := c.reader.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	var resp lactResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err
	}
	if resp.Status != "ok" {
		return nil, fmt.Errorf("LACT error: %s", string(resp.Data))
	}
	return resp.Data, nil
}

func (c lactClient) listDevices() ([]lactDevice, error) {
	data, err := c.send(lactRequest{Command: "list_devices"})
	if err != nil {
		return nil, err
	}
	var devices []lactDevice
	err = json.Unmarshal(data, &devices)
	return devices, err
}

func (c lactClient) deviceStats(id string) (lactDeviceStats, error) {
	var stats lactDeviceStats
	data, err := c.send(lactRequest{
		Command: "device_stats",
		Args: struct {
			ID string `json:"id"`
		}{ID: id},
	})
	if err != nil {
		return stats, err
	}
	err = json.Unmarshal(data, &stats)
	return stats, err
}

// lactMetrics converts one device's stats. Devices without VRAM, such as
// software renderers, are skipped (#753).
func lactMetrics(index int, d lactDevice, s lactDeviceStats) []perf.Metric {
	if s.Vram.Total == nil || *s.Vram.Total == 0 {
		return nil
	}

	// LACT device IDs end in the PCI address,
	// e.g. "1002:744C-1EAE:7905-0000:03:00.0".
	device := perf.Device{
		ID:    perf.GPUDeviceID(config.MonitorLactd, d.ID, d.ID, index),
		Index: index,
		Name:  d.Name,
	}
	g := newGPUMetrics(device)

	g.add(perf.MetricGPUMemTotal, float64(*s.Vram.Total), true, perf.UnitBytes)
	if s.Vram.Used != nil {
		g.add(perf.MetricGPUMemUsed, float64(*s.Vram.Used), true, perf.UnitBytes)
	}
	if s.BusyPercent != nil {
		g.add(perf.MetricGPUUtil, float64(*s.BusyPercent), true, perf.UnitPercent)
	}
	if s.Fan.PwmCurrent != nil {
		g.add(perf.MetricGPUFan, float64(*s.Fan.PwmCurrent)/255*100, true, perf.UnitPercent)
	}
	if s.Power.Average != nil && *s.Power.Average > 0 {
		g.add(perf.MetricGPUPower, *s.Power.Average, true, perf.UnitWatts)
	} else if s.Power.Current != nil {
		g.add(perf.MetricGPUPower, *s.Power.Current, true, perf.UnitWatts)
	}
	if s.Power.CapCurrent != nil {
		g.addPowerLimit(*s.Power.CapCurrent)
	}

	if t, ok := lactCoreTemp(s.Temps); ok {
		g.add(perf.MetricGPUTemp, t, true, perf.UnitCelsius)
	}
	// NVIDIA calls the VRAM sensor "VRAM", AMD calls it "mem".
	for _, key := range []string{"mem", "VRAM"} {
		if t, ok := s.Temps[key]; ok && t.Current != nil && *t.Current > 0 {
			g.add(perf.MetricGPUMemTemp, *t.Current, true, perf.UnitCelsius)
			break
		}
	}
	return g.out
}

// lactCoreTemp picks the edge sensor, then junction, then the only other
// sensor when there is exactly one.
func lactCoreTemp(temps map[string]lactTemp) (float64, bool) {
	for _, key := range []string{"edge", "junction", "GPU"} {
		if t, ok := temps[key]; ok && t.Current != nil {
			return *t.Current, true
		}
	}
	var found *float64
	for key, t := range temps {
		if key == "mem" || key == "VRAM" || t.Current == nil {
			continue
		}
		if found != nil {
			return 0, false // ambiguous
		}
		found = t.Current
	}
	if found == nil {
		return 0, false
	}
	return *found, true
}
