package monitor

import (
	"bufio"
	"os"
	"strings"
)

// GPU names come from ID databases that ship with the system rather than
// with a vendor tool. libdrm's amdgpu.ids (installed with Mesa) has AMD
// marketing names by device and revision, and tells apart variants that
// share a device ID, such as the Radeon 8060S and 8050S. pci.ids (hwdata)
// covers every vendor with the names lspci shows.
var (
	defaultAMDGPUIDsPaths = []string{
		"/usr/share/libdrm/amdgpu.ids",
		"/opt/amdgpu/share/libdrm/amdgpu.ids",
	}
	defaultPCIIDsPaths = []string{
		"/usr/share/hwdata/pci.ids",
		"/usr/share/misc/pci.ids",
		"/usr/share/pci.ids",
	}
)

// amdgpuMarketingName returns the name for an AMD device and revision, e.g.
// "7551" and "c0", from the first amdgpu.ids file found, or "". Like libdrm,
// it needs an exact revision match.
func amdgpuMarketingName(paths []string, device, revision string) string {
	f := openFirst(paths)
	if f == nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		// device_id,<tab>revision_id,<tab>product_name
		fields := strings.SplitN(scanner.Text(), ",", 3)
		if len(fields) != 3 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(fields[0]), device) &&
			strings.EqualFold(strings.TrimSpace(fields[1]), revision) {
			return strings.TrimSpace(fields[2])
		}
	}
	return ""
}

// pciDeviceName returns the pci.ids name for a vendor and device, e.g.
// "1002" and "7551" give "Navi 48 [Radeon AI PRO R9700]", or "".
func pciDeviceName(paths []string, vendor, device string) string {
	f := openFirst(paths)
	if f == nil {
		return ""
	}
	defer f.Close()

	// vendor lines are "vvvv  name", their devices follow as "\tdddd  name"
	inVendor := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] != '\t' {
			if inVendor {
				return ""
			}
			inVendor = strings.HasPrefix(strings.ToLower(line), vendor+"  ")
			continue
		}
		if !inVendor || strings.HasPrefix(line, "\t\t") {
			continue
		}
		if id, name, ok := strings.Cut(line[1:], "  "); ok && strings.EqualFold(id, device) {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

func openFirst(paths []string) *os.File {
	for _, p := range paths {
		if f, err := os.Open(p); err == nil { // #nosec G304 -- PCI device-id table path under /usr/share, not request input
			return f
		}
	}
	return nil
}
