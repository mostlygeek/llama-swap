//go:build linux

package hw

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestHardware_LinuxCgroupMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	limited := filepath.Join(dir, "memory.max")
	unlimited := filepath.Join(dir, "unlimited")
	if err := os.WriteFile(limited, []byte("2147483648\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unlimited, []byte("max\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := limitedMemoryCapacity(8*1024*1024*1024, []string{unlimited, limited}); got != 2*1024*1024*1024 {
		t.Fatalf("limitedMemoryCapacity() = %d", got)
	}
}

func TestHardware_LinuxZoneinfoMemoryCapacity(t *testing.T) {
	dir := t.TempDir()
	zoneinfo := `Node 0, zone DMA
        spanned  524288
        present  393216
        managed  390000
Node 0, zone Normal
        spanned  33554432
        present  33161216
        managed  32000000
Node 0, zone Device
        spanned  524288
        present  524288
        managed  0
`
	path := filepath.Join(dir, "zoneinfo")
	if err := os.WriteFile(path, []byte(zoneinfo), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := memoryFromFiles(1024, true, path, nil); got != 1024 {
		t.Fatalf("container inherited host RAM: %d", got)
	}
	if got := zoneinfoMemoryCapacity(path, 4096); got != 128*1024*1024*1024 {
		t.Fatalf("zoneinfoMemoryCapacity() = %d", got)
	}
}

func TestHardware_LinuxKFDArchitecture(t *testing.T) {
	root := t.TempDir()
	nodesRoot := filepath.Join(root, "kfd", "nodes")
	drmRoot := filepath.Join(root, "drm")
	deviceRoot := filepath.Join(root, "dev", "dri")
	pciDevice := filepath.Join(root, "pci", "0000:65:00.0")
	for _, path := range []string{
		filepath.Join(nodesRoot, "1"),
		filepath.Join(drmRoot, "renderD128"),
		deviceRoot,
		pciDevice,
	} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	properties := "gfx_target_version 110501\ndrm_render_minor 128\nvendor_id 4098\n"
	if err := os.WriteFile(filepath.Join(nodesRoot, "1", "properties"), []byte(properties), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pciDevice, "vendor"), []byte("0x1002\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deviceRoot, "renderD128"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pciDevice, filepath.Join(drmRoot, "renderD128", "device")); err != nil {
		t.Fatal(err)
	}

	got, err := detectAMDKFD(nodesRoot, drmRoot, deviceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].identity != "0000:65:00.0" || stringValue(got[0].value.Architecture) != "gfx1151" {
		t.Fatalf("detectAMDKFD() = %+v", got)
	}
}

func TestHardware_LinuxGFXTargetFormatting(t *testing.T) {
	tests := map[uint64]string{
		0:      "",
		90010:  "gfx90a",
		110000: "gfx1100",
		110501: "gfx1151",
	}
	for version, want := range tests {
		if got := formatGFXTarget(version); got != want {
			t.Errorf("formatGFXTarget(%d) = %q, want %q", version, got, want)
		}
	}
}

func TestHardware_LinuxPackageSocketCount(t *testing.T) {
	newCPU := func(root, id, packageID string) {
		topology := filepath.Join(root, id, "topology")
		if err := os.MkdirAll(topology, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(topology, "physical_package_id"), []byte(packageID+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("two packages", func(t *testing.T) {
		dir := t.TempDir()
		newCPU(dir, "cpu0", "0")
		newCPU(dir, "cpu1", "0")
		newCPU(dir, "cpu2", "1")
		if got := packageSocketCount(dir); got != 2 {
			t.Fatalf("packageSocketCount() = %d, want 2", got)
		}
	})
	t.Run("single package", func(t *testing.T) {
		dir := t.TempDir()
		newCPU(dir, "cpu0", "36")
		newCPU(dir, "cpu1", "36")
		if got := packageSocketCount(dir); got != 1 {
			t.Fatalf("packageSocketCount() = %d, want 1", got)
		}
	})
	t.Run("no topology", func(t *testing.T) {
		if got := packageSocketCount(t.TempDir()); got != 0 {
			t.Fatalf("packageSocketCount() = %d, want 0", got)
		}
	})
}

func TestHardware_LinuxSystem(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{
		"sys_vendor":      "LENOVO\n",
		"product_version": "ThinkStation PGX\n",
		"product_name":    "30KL0004FC\n",
		"product_family":  "DGX Spark\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	system := detectSystem(root)
	if stringValue(system.Vendor) != "LENOVO" || stringValue(system.Model) != "ThinkStation PGX" || stringValue(system.Family) != "DGX Spark" {
		t.Fatalf("detectSystem() = %+v", system)
	}
}

func TestHardware_LinuxSystemPlaceholders(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{
		"sys_vendor":      "To be filled by O.E.M.\n",
		"product_version": "System Product Name\n",
		"product_name":    "System Product Name\n",
		"product_family":  "Not Defined\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	system := detectSystem(root)
	if system.Vendor != nil || system.Model != nil || system.Family != nil {
		t.Fatalf("detectSystem() = %+v, want all fields nil", system)
	}
}

func TestHardware_LinuxSystemRevisionModel(t *testing.T) {
	tests := []struct {
		version string
		name    string
		want    string
	}{
		{version: "1.0\n", name: "Precision 5860 Tower", want: "Precision 5860 Tower"},
		{version: "0001\n", name: "OptiPlex 7010", want: "OptiPlex 7010"},
		{version: "Not Specified\n", name: "System X", want: "System X"},
		{version: "ThinkStation PGX\n", name: "30KL0004FC", want: "ThinkStation PGX"},
	}
	for _, test := range tests {
		t.Run(test.version, func(t *testing.T) {
			root := t.TempDir()
			for name, value := range map[string]string{"sys_vendor": "OEM\n", "product_version": test.version, "product_name": test.name + "\n"} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			system := detectSystem(root)
			if stringValue(system.Model) != test.want {
				t.Fatalf("detectSystem().Model = %q, want %q", stringValue(system.Model), test.want)
			}
		})
	}
}

func TestHardware_LinuxSystemModelFallback(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{
		"sys_vendor":      "NVIDIA\n",
		"product_version": "To be filled by O.E.M.\n",
		"product_name":    "DGX Spark\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	system := detectSystem(root)
	if stringValue(system.Vendor) != "NVIDIA" || stringValue(system.Model) != "DGX Spark" || system.Family != nil {
		t.Fatalf("detectSystem() = %+v, want model to fall back to product_name", system)
	}
}

func TestHardware_ParseROCmCSV(t *testing.T) {
	output := "device,Device Name,GUID,VRAM Total Memory (B),Card Series,GFX Version,Driver version,PCI Bus,Max Graphics Package Power (W)\n" +
		"card0,AMD Radeon,abc,25769803776,Radeon RX 7900 XTX,gfx1100,6.12.12,0000:03:00.0,339\n"
	got, err := parseROCmCSV(output)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].identity != "0000:03:00.0" || stringValue(got[0].value.Model) != "Radeon RX 7900 XTX" {
		t.Fatalf("parseROCmCSV() = %+v", got)
	}
}

func TestHardware_LocalMountsOnly(t *testing.T) {
	info := filepath.Join(t.TempDir(), "mountinfo")
	_ = os.WriteFile(info, []byte(`22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw
23 22 0:5 / /proc rw - proc proc rw
24 22 0:30 / /tmp rw - tmpfs tmpfs rw
25 22 8:17 /gguf /models\040cold ro,relatime - xfs /dev/sdb1 ro
26 22 0:40 / /mnt/nas rw - nfs4 nas:/pool rw
27 22 0:41 / /var/lib/docker/overlay2/x/merged rw - overlay overlay rw
28 22 8:2 / /boot rw - vfat /dev/sda2 rw
29 22 0:45 / /pool rw - zfs pool/data rw
30 29 0:46 / /pool ro - zfs pool/visible ro
31 22 8:2 / /hidden rw - ext4 /dev/x rw
32 31 0:7 / /hidden rw - tmpfs tmpfs rw
`), 0o644)
	var got []string
	for _, mt := range localMounts(info) {
		got = append(got, fmt.Sprintf("%s %s %v", mt.Path, mt.FSType, mt.ReadOnly))
	}
	if want := []string{"/ ext4 false", "/models cold xfs true", "/pool zfs true"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q", got)
	}
}

func TestHardware_DiskKind(t *testing.T) {
	sys := t.TempDir()
	for name, rot := range map[string]string{"sda": "1", "nvme0n1": "0"} {
		_ = os.MkdirAll(filepath.Join(sys, name, "queue"), 0o755)
		_ = os.WriteFile(filepath.Join(sys, name, "queue/rotational"), []byte(rot+"\n"), 0o644)
	}
	// A partition sits inside its disk's directory in sysfs.
	_ = os.MkdirAll(filepath.Join(sys, "sda", "sda1"), 0o755)
	_ = os.Symlink(filepath.Join(sys, "sda", "sda1"), filepath.Join(sys, "sda1"))
	for dev, want := range map[string]string{"/dev/sda1": "hdd", "/dev/nvme0n1": "ssd", "/dev/loop5": "", "pool/data": "", "/dev/sdz": ""} {
		if got := diskKind(sys, dev); got != want {
			t.Errorf("%s: %q want %q", dev, got, want)
		}
	}
}
