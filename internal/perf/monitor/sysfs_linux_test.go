//go:build linux

package monitor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixtures mirror an Intel Arc Pro B70 (xe driver) on kernel 7.1 (from
// PR #1159): hwmon temperatures labelled pkg and vram, an energy counter,
// fan RPM and max, a 32 GiB VRAM BAR, and fdinfo with the cycles engine
// format and KiB memory values.
const (
	xeDir      = "devices/pci0000:00/0000:00:01.0/0000:01:00.0/0000:03:00.0"
	xeHwmon    = xeDir + "/hwmon/hwmon9"
	xeDeviceID = "pci:0000:03:00.0"
	xeFdinfo   = `pos:	0
flags:	02000002
drm-driver:	xe
drm-client-id:	20
drm-pdev:	0000:03:00.0
drm-total-system:	0
drm-total-gtt:	2 MiB
drm-resident-gtt:	2 MiB
drm-total-vram0:	16946852 KiB
drm-resident-vram0:	16000 MiB
drm-cycles-rcs:	744
drm-total-cycles-rcs:	18956600119
drm-cycles-ccs:	386293167
drm-total-cycles-ccs:	18956600119
drm-engine-capacity-ccs:	2
`
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		path := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
}

func symlink(t *testing.T, root, link, target string) {
	t.Helper()
	path := filepath.Join(root, link)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.Symlink(target, path))
}

// fakeSysfs builds a sysfs tree with one xe dGPU with hwmon and one i915
// iGPU without hwmon, which discovery skips.
func fakeSysfs(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	igpuDir := "devices/pci0000:00/0000:00:02.0"

	writeFiles(t, root, map[string]string{
		xeDir + "/vendor":              "0x8086",
		xeDir + "/device":              "0xe223",
		xeDir + "/resource":            "0x00000041f8000000 0x00000041f8ffffff 0x000000000014220c\n0x0000000000000000 0x0000000000000000 0x0000000000000000\n0x0000004800000000 0x0000004fffffffff 0x000000000014220c\n",
		xeHwmon + "/name":              "xe",
		xeHwmon + "/temp2_input":       "48000",
		xeHwmon + "/temp2_label":       "pkg",
		xeHwmon + "/temp3_input":       "50000",
		xeHwmon + "/temp3_label":       "vram",
		xeHwmon + "/temp4_input":       "39000",
		xeHwmon + "/temp4_label":       "mctrl",
		xeHwmon + "/fan1_input":        "1074",
		xeHwmon + "/fan1_max":          "4980",
		xeHwmon + "/energy1_input":     "255045692199",
		igpuDir + "/vendor":            "0x8086",
		igpuDir + "/device":            "0x4692",
		"bus/pci/drivers/xe/.keep":     "",
		"bus/pci/drivers/i915/.keep":   "",
		"bus/pci/drivers/amdgpu/.keep": "",
	})
	symlink(t, root, xeDir+"/driver", "../../../../../bus/pci/drivers/xe")
	symlink(t, root, igpuDir+"/driver", "../../../bus/pci/drivers/i915")
	symlink(t, root, "class/drm/card0/device", "../../../"+xeDir)
	symlink(t, root, "class/drm/card1/device", "../../../"+igpuDir)
	symlink(t, root, "class/drm/renderD128/device", "../../../"+xeDir)
	return root
}

// fakeProc returns a /proc tree where pid 1234 holds the given fdinfo files
// open on render node target.
func fakeProc(t *testing.T, target string, fdinfo ...string) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "1234", "fd"), 0o755))
	for i, content := range fdinfo {
		fd := strconv.Itoa(17 + i)
		writeFiles(t, root, map[string]string{"1234/fdinfo/" + fd: content})
		symlink(t, root, "1234/fd/"+fd, target)
	}
	return root
}

func newTestSysfs(sysRoot, procRoot string) *Sysfs {
	return &Sysfs{sysRoot: sysRoot, procRoot: procRoot}
}

func collectByDevice(t *testing.T, s *Sysfs) map[string]map[string]float64 {
	t.Helper()
	metrics, err := s.Collect(context.Background())
	require.NoError(t, err)
	out := make(map[string]map[string]float64)
	for id, ms := range byDevice(metrics) {
		out[id] = byName(t, ms)
	}
	return out
}

func TestSysfs_DiscoverSkipsIGPUWithoutHwmon(t *testing.T) {
	s := newTestSysfs(fakeSysfs(t), t.TempDir())
	metrics, err := s.Collect(context.Background())
	require.NoError(t, err)
	devices := byDevice(metrics)
	require.Len(t, devices, 1)
	d := devices[xeDeviceID][0].Device()
	assert.Equal(t, "Intel xe 0xe223", d.Name)
	assert.Equal(t, perf.DeviceGPU, d.Kind)
}

func TestSysfs_NoGPUs(t *testing.T) {
	_, err := newTestSysfs(t.TempDir(), t.TempDir()).Collect(context.Background())
	assert.Error(t, err)
}

func TestSysfs_ActiveGPU(t *testing.T) {
	s := newTestSysfs(fakeSysfs(t), fakeProc(t, "/dev/dri/renderD128", xeFdinfo))
	got := collectByDevice(t, s)[xeDeviceID]

	assert.Equal(t, 48.0, got[perf.MetricGPUTemp], "pkg label")
	assert.Equal(t, 50.0, got[perf.MetricGPUMemTemp], "vram label")
	assert.InDelta(t, 1074.0/4980.0*100, got[perf.MetricGPUFan], 0.01)
	assert.Equal(t, 16946852.0*1024, got[perf.MetricGPUMemUsed], "drm-total-vram0")
	assert.Equal(t, 32.0*1024*mib, got[perf.MetricGPUMemTotal], "from the PCI BAR")
	// the first sample only seeds the energy and engine counters
	assert.NotContains(t, got, perf.MetricGPUPower)
	assert.NotContains(t, got, perf.MetricGPUUtil)
}

func TestSysfs_PowerAndUtilFromDeltas(t *testing.T) {
	sysRoot := fakeSysfs(t)
	procRoot := fakeProc(t, "/dev/dri/renderD128", xeFdinfo)
	s := newTestSysfs(sysRoot, procRoot)
	collectByDevice(t, s)

	// pretend the previous sample was 10s ago and 1500 J were used since
	g := s.gpus[0]
	g.lastEnergyAt = time.Now().Add(-10 * time.Second)
	g.lastEnergy -= 1500e6
	writeFiles(t, procRoot, map[string]string{"1234/fdinfo/17": strings.NewReplacer(
		"drm-cycles-ccs:\t386293167", "drm-cycles-ccs:\t1386293167",
		"drm-total-cycles-ccs:\t18956600119", "drm-total-cycles-ccs:\t20956600119",
	).Replace(xeFdinfo)})

	got := collectByDevice(t, s)[xeDeviceID]
	assert.InDelta(t, 150, got[perf.MetricGPUPower], 1)
	assert.InDelta(t, 25, got[perf.MetricGPUUtil], 0.01, "ccs used 1e9 of 2e9 cycles on 2 engines")
}

// An idle GPU must not be woken to read hwmon.
func TestSysfs_IdleGPUSkipsHwmon(t *testing.T) {
	sysRoot := fakeSysfs(t)
	writeFiles(t, sysRoot, map[string]string{xeHwmon + "/power1_max": "300000000"})
	s := newTestSysfs(sysRoot, t.TempDir())
	got := collectByDevice(t, s)[xeDeviceID]
	assert.Equal(t, map[string]float64{perf.MetricGPUMemTotal: 32 * 1024 * mib}, got)
}

func TestSysfs_PowerLimitChangesBetweenPolls(t *testing.T) {
	sysRoot := fakeSysfs(t)
	s := newTestSysfs(sysRoot, fakeProc(t, "/dev/dri/renderD128", xeFdinfo))
	capFile := xeHwmon + "/power1_max"

	writeFiles(t, sysRoot, map[string]string{capFile: "300000000"})
	assert.Equal(t, 300.0, collectByDevice(t, s)[xeDeviceID][perf.MetricGPUPowerLimit])
	writeFiles(t, sysRoot, map[string]string{capFile: "250500000"})
	assert.Equal(t, 250.5, collectByDevice(t, s)[xeDeviceID][perf.MetricGPUPowerLimit])
	require.NoError(t, os.Remove(filepath.Join(sysRoot, capFile)))
	assert.NotContains(t, collectByDevice(t, s)[xeDeviceID], perf.MetricGPUPowerLimit)
}

func TestSysfs_PowerLimitAttributeByDriver(t *testing.T) {
	for _, tc := range []struct {
		name, driver, max, cap string
		want                   float64
	}{
		{name: "i915 sustained only", driver: "i915", max: "300000000", want: 300},
		{name: "xe sustained and burst", driver: "xe", max: "250000000", cap: "350000000", want: 250},
		{name: "xe sustained disabled", driver: "xe", max: "0", cap: "350000000"},
		{name: "amdgpu selected cap", driver: "amdgpu", cap: "225000000", want: 225},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sysRoot := fakeSysfs(t)
			require.NoError(t, os.Remove(filepath.Join(sysRoot, xeDir, "driver")))
			symlink(t, sysRoot, xeDir+"/driver", "../../../../../bus/pci/drivers/"+tc.driver)
			files := map[string]string{xeDir + "/power/runtime_status": "active"}
			if tc.max != "" {
				files[xeHwmon+"/power1_max"] = tc.max
			}
			if tc.cap != "" {
				files[xeHwmon+"/power1_cap"] = tc.cap
			}
			writeFiles(t, sysRoot, files)

			got := collectByDevice(t, newTestSysfs(sysRoot, t.TempDir()))[xeDeviceID]
			if tc.want == 0 {
				assert.NotContains(t, got, perf.MetricGPUPowerLimit)
			} else {
				assert.Equal(t, tc.want, got[perf.MetricGPUPowerLimit])
			}
		})
	}
}

// Another container can keep the card awake without any fdinfo visible
// here. runtime_status shows that and reading it does not wake the card.
func TestSysfs_RuntimeStatusActive(t *testing.T) {
	sysRoot := fakeSysfs(t)
	writeFiles(t, sysRoot, map[string]string{xeDir + "/power/runtime_status": "active"})
	got := collectByDevice(t, newTestSysfs(sysRoot, t.TempDir()))[xeDeviceID]
	assert.Equal(t, 48.0, got[perf.MetricGPUTemp])
}

// A failed hwmon read while the card is busy reuses the last reading for
// telemetryHold, then the values are left out.
func TestSysfs_HwmonFailureReusesLastReading(t *testing.T) {
	sysRoot := fakeSysfs(t)
	s := newTestSysfs(sysRoot, fakeProc(t, "/dev/dri/renderD128", xeFdinfo))
	collectByDevice(t, s)

	require.NoError(t, os.Rename(filepath.Join(sysRoot, xeHwmon), filepath.Join(sysRoot, xeHwmon+".gone")))
	got := collectByDevice(t, s)[xeDeviceID]
	assert.Equal(t, 48.0, got[perf.MetricGPUTemp])
	assert.Equal(t, 50.0, got[perf.MetricGPUMemTemp])

	s.gpus[0].lastHwmonAt = time.Now().Add(-telemetryHold - time.Second)
	got = collectByDevice(t, s)[xeDeviceID]
	assert.NotContains(t, got, perf.MetricGPUTemp)
}

// Duplicated or inherited fds share a drm-client-id and count once.
func TestSysfs_DuplicateClientCountedOnce(t *testing.T) {
	s := newTestSysfs(fakeSysfs(t), fakeProc(t, "/dev/dri/renderD128", xeFdinfo, xeFdinfo))
	got := collectByDevice(t, s)[xeDeviceID]
	assert.Equal(t, 16946852.0*1024, got[perf.MetricGPUMemUsed])
}

// fdinfo without drm-pdev (kernels before ~6.8) is matched to the card
// through the render node's sysfs link.
func TestSysfs_FdinfoWithoutPdev(t *testing.T) {
	noPdev := strings.Replace(xeFdinfo, "drm-pdev:\t0000:03:00.0\n", "", 1)
	require.NotEqual(t, xeFdinfo, noPdev)
	s := newTestSysfs(fakeSysfs(t), fakeProc(t, "/dev/dri/renderD128", noPdev))
	got := collectByDevice(t, s)[xeDeviceID]
	assert.Equal(t, 16946852.0*1024, got[perf.MetricGPUMemUsed])
}

// With two cards, a record that matches neither is dropped instead of being
// counted on both.
func TestSysfs_UnmatchedFdinfoSkippedWithTwoGPUs(t *testing.T) {
	sysRoot := fakeSysfs(t)
	gpu2 := "devices/pci0000:00/0000:00:03.0/0000:01:00.0/0000:04:00.0"
	writeFiles(t, sysRoot, map[string]string{
		gpu2 + "/vendor":                   "0x8086",
		gpu2 + "/device":                   "0xe223",
		gpu2 + "/hwmon/hwmon8/temp1_input": "41000",
	})
	symlink(t, sysRoot, gpu2+"/driver", "../../../../../bus/pci/drivers/xe")
	symlink(t, sysRoot, "class/drm/card2/device", "../../../"+gpu2)

	noPdev := strings.Replace(xeFdinfo, "drm-pdev:\t0000:03:00.0\n", "", 1)
	s := newTestSysfs(sysRoot, fakeProc(t, "/dev/dri/renderD999", noPdev))
	require.Len(t, s.gpus, 0) // discovered on first Collect
	devices := collectByDevice(t, s)
	require.Len(t, s.gpus, 2)
	// neither card is in use, so only the BAR size of the first is known
	assert.Equal(t, map[string]map[string]float64{
		xeDeviceID: {perf.MetricGPUMemTotal: 32 * 1024 * mib},
	}, devices)
}

// A GPU plugged in after the first reading, e.g. an eGPU, is picked up, and
// the GPUs already known keep their state.
func TestSysfs_DiscoversAddedGPU(t *testing.T) {
	sysRoot := fakeSysfs(t)
	s := newTestSysfs(sysRoot, t.TempDir())
	collectByDevice(t, s)
	require.Len(t, s.gpus, 1)
	first := s.gpus[0]

	gpu2 := "devices/pci0000:00/0000:00:03.0/0000:01:00.0/0000:04:00.0"
	writeFiles(t, sysRoot, map[string]string{
		gpu2 + "/vendor":                   "0x8086",
		gpu2 + "/device":                   "0xe223",
		gpu2 + "/hwmon/hwmon8/temp1_input": "41000",
	})
	symlink(t, sysRoot, gpu2+"/driver", "../../../../../bus/pci/drivers/xe")
	symlink(t, sysRoot, "class/drm/card2/device", "../../../"+gpu2)

	collectByDevice(t, s)
	require.Len(t, s.gpus, 2)
	assert.Same(t, first, s.gpus[0])

	require.NoError(t, os.Remove(filepath.Join(sysRoot, "class/drm/card2/device")))
	require.NoError(t, os.Remove(filepath.Join(sysRoot, "class/drm/card2")))
	collectByDevice(t, s)
	require.Len(t, s.gpus, 1)
}

func TestSysfs_Amdgpu(t *testing.T) {
	root := t.TempDir()
	amdDir := "devices/pci0000:00/0000:00:01.0/0000:01:00.0"
	writeFiles(t, root, map[string]string{
		amdDir + "/vendor":                      "0x1002",
		amdDir + "/device":                      "0x7551",
		amdDir + "/gpu_busy_percent":            "42",
		amdDir + "/mem_info_vram_total":         strconv.Itoa(32 * 1024 * mib),
		amdDir + "/mem_info_vram_used":          strconv.Itoa(8 * 1024 * mib),
		amdDir + "/mem_info_vram_vendor":        "samsung",
		amdDir + "/mem_info_gtt_total":          strconv.Itoa(64 * 1024 * mib),
		amdDir + "/mem_info_gtt_used":           strconv.Itoa(14 * mib),
		amdDir + "/power/runtime_status":        "active",
		amdDir + "/hwmon/hwmon4/temp1_input":    "60000",
		amdDir + "/hwmon/hwmon4/temp1_label":    "edge",
		amdDir + "/hwmon/hwmon4/temp3_input":    "70000",
		amdDir + "/hwmon/hwmon4/temp3_label":    "mem",
		amdDir + "/hwmon/hwmon4/pwm1":           "51",
		amdDir + "/hwmon/hwmon4/power1_average": "15000000",
		"bus/pci/drivers/amdgpu/.keep":          "",
	})
	symlink(t, root, amdDir+"/driver", "../../../../bus/pci/drivers/amdgpu")
	symlink(t, root, "class/drm/card0/device", "../../../"+amdDir)

	got := collectByDevice(t, newTestSysfs(root, t.TempDir()))["pci:0000:01:00.0"]
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:     60,
		perf.MetricGPUMemTemp:  70,
		perf.MetricGPUFan:      20,
		perf.MetricGPUPower:    15,
		perf.MetricGPUUtil:     42,
		perf.MetricGPUMemUsed:  8 * 1024 * mib,
		perf.MetricGPUMemTotal: 32 * 1024 * mib,
	}, got, "a discrete card reports VRAM only, not GTT")
}

func TestSysfs_AmdgpuAPU(t *testing.T) {
	// a Strix Halo APU: a 512 MiB carveout plus GTT in system RAM
	apu := func(t *testing.T, extra map[string]string) map[string]float64 {
		t.Helper()
		root := t.TempDir()
		dir := "devices/pci0000:00/0000:00:08.1/0000:c2:00.0"
		files := map[string]string{
			dir + "/vendor":                "0x1002",
			dir + "/device":                "0x1586",
			dir + "/gpu_busy_percent":      "3",
			dir + "/mem_info_vram_total":   strconv.Itoa(512 * mib),
			dir + "/mem_info_vram_used":    strconv.Itoa(155 * mib),
			dir + "/mem_info_gtt_total":    strconv.Itoa(108000 * mib),
			dir + "/mem_info_gtt_used":     strconv.Itoa(17 * mib),
			dir + "/power/runtime_status":  "suspended",
			"bus/pci/drivers/amdgpu/.keep": "",
		}
		for k, v := range extra {
			files[dir+"/"+k] = v
		}
		writeFiles(t, root, files)
		symlink(t, root, dir+"/driver", "../../../../bus/pci/drivers/amdgpu")
		symlink(t, root, "class/drm/card1/device", "../../../"+dir)
		return collectByDevice(t, newTestSysfs(root, t.TempDir()))["pci:0000:c2:00.0"]
	}

	for name, extra := range map[string]map[string]string{
		"no vram vendor or board info": nil,
		"uma directory":                {"uma/carveout": "0", "board_info": "type : cem"},
	} {
		got := apu(t, extra)
		assert.Equal(t, float64((512+108000)*mib), got[perf.MetricGPUMemTotal], name)
		assert.Equal(t, float64((155+17)*mib), got[perf.MetricGPUMemUsed], name)
		assert.Equal(t, 0.0, got[perf.MetricGPUUtil], "%s: suspended, gpu_busy_percent is not read", name)
	}

	// board_info alone marks a discrete card
	got := apu(t, map[string]string{"board_info": "type : cem"})
	assert.Equal(t, float64(512*mib), got[perf.MetricGPUMemTotal])
}

func TestSysfs_ParseSizeKiB(t *testing.T) {
	for in, want := range map[string]uint64{
		"16946852 KiB": 16946852,
		"16000 MiB":    16000 * 1024,
		"2 GiB":        2 * 1024 * 1024,
		"1048576":      1024,
		"0":            0,
	} {
		got, ok := parseSizeKiB(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
}

func TestSysfs_EngineUtilNanoseconds(t *testing.T) {
	t0 := time.Now()
	pct := make(map[string]float64)
	prev := fdInfoEngines(map[string]string{"drm-engine-render": "0 ns"}, nil, t0, pct)
	assert.Empty(t, pct)
	fdInfoEngines(map[string]string{"drm-engine-render": "500000000 ns"}, prev, t0.Add(time.Second), pct)
	assert.InDelta(t, 50, pct["render"], 0.01)
}

// A group of engines reports its busy time summed over all of them.
func TestSysfs_EngineUtilCapacity(t *testing.T) {
	t0 := time.Now()
	kv := func(ns string) map[string]string {
		return map[string]string{"drm-engine-vcs": ns + " ns", "drm-engine-capacity-vcs": "2"}
	}
	pct := make(map[string]float64)
	prev := fdInfoEngines(kv("0"), nil, t0, pct)
	fdInfoEngines(kv("1000000000"), prev, t0.Add(time.Second), pct)
	assert.InDelta(t, 50, pct["vcs"], 0.01, "1s busy over 2 engines in 1s")
}

// A counter that goes backwards keeps its previous, larger value and time,
// so catching up is not counted as new work.
func TestSysfs_EngineUtilCounterGoesBack(t *testing.T) {
	t0 := time.Now()
	ns := func(v string) map[string]string { return map[string]string{"drm-engine-render": v + " ns"} }
	pct := make(map[string]float64)
	s := fdInfoEngines(ns("1000000000"), nil, t0, pct)
	s = fdInfoEngines(ns("500000000"), s, t0.Add(time.Second), pct)
	assert.Empty(t, pct)
	fdInfoEngines(ns("1100000000"), s, t0.Add(2*time.Second), pct)
	assert.InDelta(t, 5, pct["render"], 0.01, "0.1s busy since the larger value 2s ago")
}

func TestSysfs_GPUNames(t *testing.T) {
	ids := t.TempDir()
	writeFiles(t, ids, map[string]string{
		"amdgpu.ids": "# List of AMDGPU IDs\n#\n# device_id,\trevision_id,\tproduct_name\n\n1.0.0\n" +
			"1586,\tC1,\tRadeon 8060S Graphics\n1586,\tC2,\tRadeon 8050S Graphics\n7551,\tC0,\tAMD Radeon AI PRO R9700\n",
		"pci.ids": "# pci.ids\n1002  Advanced Micro Devices, Inc. [AMD/ATI]\n" +
			"\t7550  Navi 48 [Radeon RX 9070 XT]\n\t\t1002 7550  Subsystem\n\t7551  Navi 48 [Radeon AI PRO R9700]\n" +
			"8086  Intel Corporation\n\te223  Battlemage G31 [Intel Graphics]\n",
	})
	s := &Sysfs{amdgpuIDs: []string{filepath.Join(ids, "missing"), filepath.Join(ids, "amdgpu.ids")}, pciIDs: []string{filepath.Join(ids, "pci.ids")}}

	dev := func(vendor, device, revision string) string {
		d := t.TempDir()
		writeFiles(t, d, map[string]string{"vendor": vendor, "device": device, "revision": revision})
		return d
	}
	for _, tc := range []struct {
		vendor, device, revision, want string
	}{
		{"0x1002", "0x7551", "0xc0", "AMD Radeon AI PRO R9700"},
		// variants sharing a device ID differ by revision
		{"0x1002", "0x1586", "0xc1", "Radeon 8060S Graphics"},
		{"0x1002", "0x1586", "0xc2", "Radeon 8050S Graphics"},
		// unknown revision falls back to pci.ids
		{"0x1002", "0x7551", "0xc8", "AMD Navi 48 [Radeon AI PRO R9700]"},
		{"0x1002", "0x7550", "0xc0", "AMD Navi 48 [Radeon RX 9070 XT]"},
		{"0x8086", "0xe223", "0x00", "Intel Battlemage G31 [Intel Graphics]"},
		// not in either database
		{"0x1002", "0x9999", "0x00", "AMD amdgpu 0x9999"},
	} {
		driver := "amdgpu"
		if tc.vendor == "0x8086" {
			driver = "xe"
		}
		assert.Equal(t, tc.want, s.gpuName(dev(tc.vendor, tc.device, tc.revision), driver), tc.device+"/"+tc.revision)
	}

	// without the databases
	assert.Equal(t, "AMD amdgpu 0x7551", (&Sysfs{}).gpuName(dev("0x1002", "0x7551", "0xc0"), "amdgpu"))
}

// sysfsFixture builds a sysfs tree from a sysfs.json file list.
func sysfsFixture(t *testing.T, dir string) string {
	t.Helper()
	var fixture struct {
		Files    map[string]string `json:"files"`
		Symlinks map[string]string `json:"symlinks"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFixture(t, dir+"/sysfs.json")), &fixture))
	root := t.TempDir()
	writeFiles(t, root, fixture.Files)
	for link, target := range fixture.Symlinks {
		symlink(t, root, link, target)
	}
	return root
}

func TestSysfs_StrixHaloR9700(t *testing.T) {
	const dir = "sysfs/strix-halo-r9700"
	s := newTestSysfs(sysfsFixture(t, dir), t.TempDir())
	s.amdgpuIDs = []string{filepath.Join("testdata", dir, "amdgpu.ids")}
	s.pciIDs = []string{filepath.Join("testdata", dir, "pci.ids")}

	metrics, err := s.Collect(context.Background())
	require.NoError(t, err)
	devices := byDevice(metrics)
	require.Len(t, devices, 2)

	r9700 := devices["pci:0000:05:00.0"]
	require.NotEmpty(t, r9700)
	rpm := 2014.0
	assert.Equal(t, "AMD Radeon AI PRO R9700", r9700[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:     22,
		perf.MetricGPUMemTemp:  20,
		perf.MetricGPUFan:      rpm / 6500 * 100,
		perf.MetricGPUPower:    1,
		perf.MetricGPUUtil:     0,
		perf.MetricGPUMemUsed:  59949056,
		perf.MetricGPUMemTotal: 34208743424,
	}, byName(t, r9700), "a discrete card reports VRAM only")

	apu := devices["pci:0000:c2:00.0"]
	require.NotEmpty(t, apu)
	assert.Equal(t, "Radeon 8060S Graphics", apu[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:     37,
		perf.MetricGPUPower:    7.042,
		perf.MetricGPUUtil:     0,
		perf.MetricGPUMemUsed:  163246080 + 18661376,
		perf.MetricGPUMemTotal: 536870912 + 113246208000,
	}, byName(t, apu), "the APU adds GTT to its carveout")
}
