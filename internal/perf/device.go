package perf

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// rePCIAddress matches a PCI address with an optional domain, e.g.
// "00000000:03:00.0" (nvidia-smi), "0000:03:00.0" (sysfs, rocm-smi) or
// "03:00.0".
// The address must start the string or follow a character that cannot be
// part of it, such as the "-" in a LACT device ID.
var rePCIAddress = regexp.MustCompile(`(?i)(?:^|[^0-9a-f:])(?:([0-9a-f]{1,8}):)?([0-9a-f]{1,2}):([0-9a-f]{1,2})\.([0-7])$`)

// NormalizePCIAddress formats a PCI address as "dddd:bb:dd.f" in lower case
// so every monitor reports the same GPU with the same ID. The address may be
// the end of a longer string, such as a LACT device ID
// ("1002:744C-1EAE:7905-0000:03:00.0"). It returns "" if s does not end in a
// PCI address.
func NormalizePCIAddress(s string) string {
	m := rePCIAddress.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return ""
	}
	var domain uint64
	if m[1] != "" {
		var err error
		if domain, err = strconv.ParseUint(m[1], 16, 32); err != nil || domain > 0xffff {
			return ""
		}
	}
	bus, _ := strconv.ParseUint(m[2], 16, 8)
	dev, _ := strconv.ParseUint(m[3], 16, 8)
	fn, _ := strconv.ParseUint(m[4], 16, 8)
	return fmt.Sprintf("%04x:%02x:%02x.%x", domain, bus, dev, fn)
}

// GPUDeviceID returns the Device.ID for a GPU. Monitors should pass every
// identifier they have, the first usable one wins:
//
//   - pci: the PCI address, which every tool on the same host agrees on, so
//     the same GPU seen by two monitors is merged. Returned as "pci:<addr>".
//   - uuid: a vendor UUID, e.g. "GPU-1234...". Returned as "uuid:<uuid>".
//   - otherwise "<monitor>:<index>", which never merges with other monitors.
func GPUDeviceID(monitor, pci, uuid string, index int) string {
	if addr := NormalizePCIAddress(pci); addr != "" {
		return "pci:" + addr
	}
	if uuid = strings.TrimSpace(uuid); uuid != "" && !IsNotAvailable(uuid) {
		return "uuid:" + uuid
	}
	return fmt.Sprintf("%s:%d", monitor, index)
}

// IsNotAvailable reports whether a tool's field means "no value", such as
// "N/A" or "[Not Supported]".
func IsNotAvailable(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "n/a", "[n/a]", "[not supported]", "not supported", "unknown", "-":
		return true
	}
	return false
}

// ParseFloat parses a numeric field from a tool's output. ok is false for
// empty, "N/A", "[Not Supported]" and other non-numeric values, so callers
// can leave the metric out instead of reporting 0.
func ParseFloat(s string) (v float64, ok bool) {
	s = strings.TrimSpace(s)
	if IsNotAvailable(s) {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
