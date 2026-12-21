package monitor

import (
	"testing"

	"github.com/shirou/gopsutil/v4/cpu"
	psnet "github.com/shirou/gopsutil/v4/net"
	"github.com/stretchr/testify/assert"
)

// The interfaces gopsutil lists on rtx3070ti-680m, a Windows 11 laptop.
func TestSysmon_WindowsSkippedInterfaces(t *testing.T) {
	ifaces := psnet.InterfaceStatList{
		{Name: "Tailscale", Flags: []string{"up"}},
		{Name: "Ethernet", Flags: []string{"up", "broadcast", "multicast"}},
		{Name: "Local Area Connection* 9", Flags: []string{"broadcast", "multicast"}},
		{Name: "Local Area Connection* 10", Flags: []string{"broadcast", "multicast"}},
		{Name: "Wi-Fi", Flags: []string{"up", "broadcast", "multicast"}},
		{Name: "Bluetooth Network Connection", Flags: []string{"broadcast", "multicast"}},
		{Name: "Loopback Pseudo-Interface 1", Flags: []string{"up", "loopback", "multicast"}},
	}
	assert.Equal(t, map[string]bool{
		"Local Area Connection* 9":     true,
		"Local Area Connection* 10":    true,
		"Bluetooth Network Connection": true,
		"Loopback Pseudo-Interface 1":  true,
	}, windowsSkippedInterfaces(ifaces))
}

func TestSysmon_CPUUsage(t *testing.T) {
	prev := []cpu.TimesStat{
		{User: 100, System: 50, Idle: 850},
		{User: 10, Idle: 990},
	}
	cur := []cpu.TimesStat{
		{User: 130, System: 70, Idle: 900, Iowait: 0}, // 50 busy of 100
		{User: 10, Idle: 1090},                        // idle
	}
	assert.Equal(t, []float64{50, 0}, cpuUsage(prev, cur, "linux"))

	assert.Nil(t, cpuUsage(nil, cur, "linux"), "no previous reading")
	assert.Nil(t, cpuUsage(prev[:1], cur, "linux"), "CPU count changed")

	// same count, but cpu1 went offline and cpu2 came online
	named := func(ts []cpu.TimesStat, names ...string) []cpu.TimesStat {
		out := append([]cpu.TimesStat(nil), ts...)
		for i := range out {
			out[i].CPU = names[i]
		}
		return out
	}
	assert.Nil(t, cpuUsage(named(prev, "cpu0", "cpu1"), named(cur, "cpu0", "cpu2"), "linux"), "CPU set changed")
	assert.Equal(t, 2, cpuNumber(cpu.TimesStat{CPU: "cpu2"}, 1))
	assert.Equal(t, 1, cpuNumber(cpu.TimesStat{}, 1), "no number in the name")

	// iowait counts as idle; on Linux guest time is already in user time
	io := []cpu.TimesStat{{User: 100, System: 50, Idle: 850, Iowait: 100, Guest: 40}}
	assert.Equal(t, []float64{0}, cpuUsage(prev[:1], io, "linux"))
}
