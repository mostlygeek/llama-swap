package perf

import (
	"math"
	"regexp"
	"strings"
	"time"
)

// GPUUtilization is one GPU utilization reading: the percentage of the GPU's
// processing capacity in use, and when it was sampled.
type GPUUtilization struct {
	Percent   float64
	SampledAt time.Time
}

// reGPUUUID matches a full NVIDIA GPU UUID: the "GPU-" prefix and the
// 8-4-4-4-12 hexadecimal groups nvidia-smi reports. Abbreviated forms such as
// "GPU-6f0" are accepted by llama.cpp for device selection but are not stable
// identities, and MIG UUIDs identify part of a GPU, not the whole card.
var reGPUUUID = regexp.MustCompile(`(?i)^GPU-([0-9a-f]{8})-([0-9a-f]{4})-([0-9a-f]{4})-([0-9a-f]{4})-([0-9a-f]{12})$`)

// GPUUtilizationByUUID returns the latest utilization sample of each NVIDIA
// GPU in metrics, keyed by its full GPU UUID in canonical form, e.g.
// "GPU-12345678-1234-1234-1234-123456789abc".
//
// The UUID comes from Device.VendorUUID, or from a "uuid:" Device.ID when the
// monitor had no vendor UUID. Devices identified only by index, name or a PCI
// address are ignored: those are not stable GPU identities.
//
// Only gpu.util readings from a GPU device, in percent, with a finite value
// between 0 and 100 and a non-zero time, are used. The newest sample wins;
// between samples with the same time the higher utilization wins, so a tie
// never under-reports load. SampledAt is the metric's own time, kept for
// consumers that decide whether a sample is stale.
func GPUUtilizationByUUID(metrics []Metric) map[string]GPUUtilization {
	out := make(map[string]GPUUtilization)
	for _, m := range metrics {
		if m == nil || m.Name() != MetricGPUUtil || m.Unit() != UnitPercent {
			continue
		}
		device := m.Device()
		if device.Kind != DeviceGPU {
			continue
		}
		uuid := canonicalGPUUUID(device.VendorUUID)
		if uuid == "" && hasUUIDPrefix(device.ID) {
			uuid = canonicalGPUUUID(device.ID)
		}
		if uuid == "" {
			continue
		}
		v := m.Value()
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
			continue
		}
		at := m.Time()
		if at.IsZero() {
			continue
		}
		prev, seen := out[uuid]
		if seen && (at.Before(prev.SampledAt) || (at.Equal(prev.SampledAt) && v <= prev.Percent)) {
			continue
		}
		out[uuid] = GPUUtilization{Percent: v, SampledAt: at}
	}
	return out
}

// canonicalGPUUUID formats a vendor UUID or "uuid:" device ID as
// "GPU-xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx": uppercase GPU prefix and
// lowercase hexadecimal. It returns "" for anything that is not a full GPU
// UUID, including abbreviated values such as "GPU-6f0" or "gpu-foo".
func canonicalGPUUUID(s string) string {
	s = strings.TrimSpace(s)
	if hasUUIDPrefix(s) {
		s = strings.TrimSpace(s[len("uuid:"):])
	}
	m := reGPUUUID.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return "GPU-" + strings.ToLower(strings.Join(m[1:], "-"))
}

// hasUUIDPrefix reports whether s is a device ID in the "uuid:" form.
func hasUUIDPrefix(s string) bool {
	const prefix = "uuid:"
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}
