//go:build linux

package monitor

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// Sysfs reads GPU stats from Linux kernel interfaces, so it works without
// vendor tools (nvidia-smi, rocm-smi) or the LACT daemon:
//
//   - hwmon of any DRM card: temperatures by label, fan, power from
//     power1_average or energy1_input deltas
//   - amdgpu: gpu_busy_percent and mem_info_vram_{used,total}, plus
//     mem_info_gtt_{used,total} on APUs, which use system memory
//   - other drivers (Intel xe, i915, ...): DRM fdinfo of processes holding
//     the card's render node, for engine utilization and VRAM per process,
//     matched to the card by its PCI address
//
// Nothing needs root: hwmon and PCI resource files are world readable, and
// /proc/<pid>/fdinfo is readable for processes of the same user, which
// includes llama-swap's own backends. Other processes are skipped.
//
// Reading hwmon or gpu_busy_percent wakes a runtime suspended GPU, so they
// are only read while the card is in use: a process holds its render node,
// or the kernel's runtime PM status is "active". Reading those never wakes
// the card.
type Sysfs struct {
	schedule
	sysRoot  string
	procRoot string

	// ID databases for GPU names; see gpuname_linux.go
	amdgpuIDs []string
	pciIDs    []string

	mu    sync.Mutex
	gpus  []*sysfsGPU // nil until discovered
	cards []string    // the card directories gpus was discovered from

	// renderNodePCI caches render node name -> PCI address ("" if unknown)
	renderNodePCI map[string]string
}

var _ perf.Collector = (*Sysfs)(nil)

func NewSysfs() *Sysfs {
	return &Sysfs{
		sysRoot:   "/sys",
		procRoot:  "/proc",
		amdgpuIDs: defaultAMDGPUIDsPaths,
		pciIDs:    defaultPCIIDsPaths,
	}
}

func (s *Sysfs) Name() string { return config.MonitorSysfs }

func (s *Sysfs) Collect(ctx context.Context) ([]perf.Metric, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Listing the cards is cheap, so do it every poll and discover again
	// when a GPU is added or removed, e.g. an eGPU being plugged in.
	if cards := s.listCards(); s.gpus == nil || !slices.Equal(cards, s.cards) {
		s.gpus = s.discover(cards, s.gpus)
		s.cards = cards
		s.renderNodePCI = nil
		if len(s.gpus) == 0 {
			s.gpus = nil
			return nil, errors.New("sysfs: no GPU with hwmon sensors or the amdgpu driver found in /sys/class/drm")
		}
	}

	now := time.Now()
	fds := s.readFdInfo()
	var out []perf.Metric
	for i, g := range s.gpus {
		out = append(out, g.poll(now, i, s.sysRoot, fds, len(s.gpus) > 1)...)
	}
	return out, nil
}

// telemetryHold is how long the last good hwmon reading is reused when a
// read fails while the card is busy, e.g. while it resumes from suspend.
const telemetryHold = 30 * time.Second

// minVRAMBarBytes is the smallest PCI BAR counted as VRAM when the driver
// does not report the VRAM size.
const minVRAMBarBytes = 1 << 30

type sysfsGPU struct {
	name           string
	pci            string // PCI address, "" for non PCI devices
	devPath        string // .../cardN/device
	hwmon          string // "" if none
	powerLimitAttr string
	amdgpu         bool
	apu            bool    // an amdgpu APU, whose memory is mostly shared system RAM
	barTotal       float64 // bytes, from the largest PCI BAR; 0 if unknown

	// energy counter state for power from energy1_input
	lastEnergy   uint64
	lastEnergyAt time.Time

	// fdinfo engine counters per drm-client-id from the previous poll
	engines map[string]map[string]fdEngineSample

	lastHwmon   hwmonReading
	lastHwmonAt time.Time
}

// hwmonReading holds the values read from a card's hwmon directory. Missing
// values are -1.
type hwmonReading struct {
	temp, memTemp, fan, power float64
}

func (r hwmonReading) any() bool {
	return r.temp >= 0 || r.memTemp >= 0 || r.fan >= 0 || r.power >= 0
}

type fdEngineSample struct {
	cycles      uint64    // drm-cycles-<engine>
	totalCycles uint64    // drm-total-cycles-<engine>
	ns          uint64    // drm-engine-<engine>: "<n> ns"
	capacity    uint64    // drm-engine-capacity-<engine>, engines in the group
	at          time.Time // when ns was read
}

// discover finds the DRM cards worth reporting: those with hwmon sensors,
// and amdgpu cards whose driver counters work without hwmon.
// listCards returns the DRM card directories, sorted.
func (s *Sysfs) listCards() []string {
	matches, _ := filepath.Glob(filepath.Join(s.sysRoot, "class", "drm", "card[0-9]*"))
	var cards []string
	for _, card := range matches {
		if isDigits(strings.TrimPrefix(filepath.Base(card), "card")) {
			cards = append(cards, card) // skip connectors such as card0-DP-1
		}
	}
	sort.Strings(cards)
	return cards
}

// discover finds the GPUs among cards. GPUs in prev that are still present
// are kept, so their energy and engine counters carry over.
func (s *Sysfs) discover(cards []string, prev []*sysfsGPU) []*sysfsGPU {
	known := make(map[string]*sysfsGPU, len(prev))
	for _, g := range prev {
		known[g.devPath] = g
	}

	var gpus []*sysfsGPU
	for _, card := range cards {
		devPath := filepath.Join(card, "device")
		if g, ok := known[devPath]; ok && g.pci == perf.NormalizePCIAddress(linkTargetBase(devPath)) {
			gpus = append(gpus, g)
			continue
		}
		driver := linkTargetBase(filepath.Join(devPath, "driver"))
		if driver == "" {
			continue
		}
		hwmon := firstGlob(filepath.Join(devPath, "hwmon", "hwmon*"))
		amdgpu := driver == "amdgpu"
		if hwmon == "" && !amdgpu {
			continue // an iGPU without sensors is not worth reporting
		}

		powerLimitAttr := "power1_cap"
		if driver == "i915" || driver == "xe" {
			// The Intel ABI uses power1_max for PL1. On Xe, power1_cap is PL2.
			powerLimitAttr = "power1_max"
		}
		g := &sysfsGPU{
			name:           s.gpuName(devPath, driver),
			pci:            perf.NormalizePCIAddress(linkTargetBase(devPath)),
			devPath:        devPath,
			hwmon:          hwmon,
			powerLimitAttr: powerLimitAttr,
			amdgpu:         amdgpu,
			apu:            amdgpu && isAMDAPU(devPath),
			engines:        make(map[string]map[string]fdEngineSample),
		}
		if g.pci != "" {
			g.barTotal = largestBar(filepath.Join(devPath, "resource"))
		}
		gpus = append(gpus, g)
	}
	return gpus
}

func (g *sysfsGPU) poll(now time.Time, index int, sysRoot string, fds []fdInfo, multiGPU bool) []perf.Metric {
	m := newGPUMetrics(perf.Device{
		ID:    perf.GPUDeviceID(config.MonitorSysfs, g.pci, "", index),
		Index: index,
		Name:  g.name,
	})

	util, utilOK, memUsed, memUsedOK, inUse := g.fdStats(now, fds, multiGPU)
	status := readString(filepath.Join(g.devPath, "power", "runtime_status"))
	active := inUse || status == "active"

	if active {
		hw := g.readHwmon(now)
		if hw.any() {
			g.lastHwmon, g.lastHwmonAt = hw, now
		} else if now.Sub(g.lastHwmonAt) < telemetryHold {
			hw = g.lastHwmon
		}
		m.add(perf.MetricGPUTemp, hw.temp, hw.temp >= 0, perf.UnitCelsius)
		m.add(perf.MetricGPUMemTemp, hw.memTemp, hw.memTemp >= 0, perf.UnitCelsius)
		m.add(perf.MetricGPUFan, hw.fan, hw.fan >= 0, perf.UnitPercent)
		m.add(perf.MetricGPUPower, hw.power, hw.power >= 0, perf.UnitWatts)
		if g.hwmon != "" {
			capMicrowatts, _ := readInt(filepath.Join(g.hwmon, g.powerLimitAttr))
			m.addPowerLimit(float64(capMicrowatts) / 1e6)
		}
	}

	memTotal, memTotalOK := g.barTotal, g.barTotal > 0
	if g.amdgpu {
		// amdgpu's counters cover every process. gpu_busy_percent asks the
		// firmware, which wakes a suspended card on older kernels, but a
		// suspended card is idle anyway. The memory counters never wake it.
		if active {
			if v, ok := readInt(filepath.Join(g.devPath, "gpu_busy_percent")); ok {
				util, utilOK = float64(v), true
			}
		} else if status == "suspended" {
			util, utilOK = 0, true
		}
		if v, ok := readInt(filepath.Join(g.devPath, "mem_info_vram_total")); ok && v > 0 {
			memTotal, memTotalOK = float64(v), true
		}
		if v, ok := readInt(filepath.Join(g.devPath, "mem_info_vram_used")); ok {
			memUsed, memUsedOK = float64(v), true
		}
		if g.apu {
			// VRAM is only the carveout reserved at boot; the GPU allocates
			// most of its memory from system RAM through GTT
			if v, ok := readInt(filepath.Join(g.devPath, "mem_info_gtt_total")); ok && memTotalOK {
				memTotal += float64(v)
			}
			if v, ok := readInt(filepath.Join(g.devPath, "mem_info_gtt_used")); ok && memUsedOK {
				memUsed += float64(v)
			}
		}
	}
	m.add(perf.MetricGPUUtil, util, utilOK, perf.UnitPercent)
	m.add(perf.MetricGPUMemUsed, memUsed, memUsedOK, perf.UnitBytes)
	m.add(perf.MetricGPUMemTotal, memTotal, memTotalOK, perf.UnitBytes)
	return m.out
}

// readHwmon reads the card's sensors. A failed read is retried once, since
// the first read of a suspended card often fails while it resumes.
func (g *sysfsGPU) readHwmon(now time.Time) hwmonReading {
	if g.hwmon == "" {
		return hwmonReading{-1, -1, -1, -1}
	}
	r := g.readHwmonOnce(now)
	if !r.any() {
		time.Sleep(100 * time.Millisecond)
		r = g.readHwmonOnce(time.Now())
	}
	return r
}

func (g *sysfsGPU) readHwmonOnce(now time.Time) hwmonReading {
	r := hwmonReading{-1, -1, -1, -1}

	var firstTemp float64 = -1
	for i := 1; i <= 32; i++ {
		v, ok := readInt(filepath.Join(g.hwmon, "temp"+strconv.Itoa(i)+"_input"))
		if !ok || v <= 0 {
			continue
		}
		c := float64(v) / 1000
		if firstTemp < 0 {
			firstTemp = c
		}
		label := strings.ToLower(readString(filepath.Join(g.hwmon, "temp"+strconv.Itoa(i)+"_label")))
		switch {
		case r.temp < 0 && labelHasPrefix(label, "edge", "gpu", "pkg", "package"):
			r.temp = c
		case r.memTemp < 0 && labelHasPrefix(label, "mem", "vram"):
			r.memTemp = c
		}
	}
	if r.temp < 0 {
		r.temp = firstTemp
	}

	// fan: RPM against the max RPM if known, else the PWM duty cycle
	if rpm, ok := readInt(filepath.Join(g.hwmon, "fan1_input")); ok {
		if rpmMax, ok := readInt(filepath.Join(g.hwmon, "fan1_max")); ok && rpmMax > 0 {
			r.fan = min(100, float64(rpm)/float64(rpmMax)*100)
		}
	}
	if r.fan < 0 {
		if pwm, ok := readInt(filepath.Join(g.hwmon, "pwm1")); ok {
			r.fan = float64(pwm) / 255 * 100
		}
	}

	// power: the average in µW if the driver has it (amdgpu), else the
	// change of the energy counter in µJ (xe, i915)
	if avg, ok := readInt(filepath.Join(g.hwmon, "power1_average")); ok && avg > 0 {
		r.power = float64(avg) / 1e6
	} else if energy, ok := readUint(filepath.Join(g.hwmon, "energy1_input")); ok {
		if !g.lastEnergyAt.IsZero() && energy >= g.lastEnergy && now.After(g.lastEnergyAt) {
			r.power = float64(energy-g.lastEnergy) / now.Sub(g.lastEnergyAt).Seconds() / 1e6
		}
		g.lastEnergy, g.lastEnergyAt = energy, now
	}
	return r
}

// fdInfo is one DRM file descriptor of a process.
type fdInfo struct {
	pci string // PCI address of the card, "" if unknown
	kv  map[string]string
}

// readFdInfo reads the fdinfo of every render node file descriptor this
// process can see.
func (s *Sysfs) readFdInfo() []fdInfo {
	procs, err := os.ReadDir(s.procRoot)
	if err != nil {
		return nil
	}
	var out []fdInfo
	for _, p := range procs {
		if !isDigits(p.Name()) {
			continue
		}
		fdDir := filepath.Join(s.procRoot, p.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue // another user's process
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil || !strings.HasPrefix(target, "/dev/dri/renderD") {
				continue
			}
			kv := parseFdInfo(filepath.Join(s.procRoot, p.Name(), "fdinfo", fd.Name()))
			if len(kv) == 0 {
				continue
			}
			// drm-pdev names the card on kernels from about 6.8; on older
			// ones resolve the render node through sysfs
			pci := perf.NormalizePCIAddress(kv["drm-pdev"])
			if pci == "" {
				pci = s.renderNodeAddress(filepath.Base(target))
			}
			out = append(out, fdInfo{pci: pci, kv: kv})
		}
	}
	return out
}

func (s *Sysfs) renderNodeAddress(node string) string {
	if s.renderNodePCI == nil {
		s.renderNodePCI = make(map[string]string)
	}
	addr, ok := s.renderNodePCI[node]
	if !ok {
		addr = perf.NormalizePCIAddress(linkTargetBase(filepath.Join(s.sysRoot, "class", "drm", node, "device")))
		s.renderNodePCI[node] = addr
	}
	return addr
}

// fdStats sums VRAM and engine utilization over the fdinfo records of this
// card. inUse reports whether any process holds the card's render node.
// Records that cannot be matched to a card are only counted when there is a
// single card.
func (g *sysfsGPU) fdStats(now time.Time, fds []fdInfo, multiGPU bool) (util float64, utilOK bool, vram float64, vramOK bool, inUse bool) {
	enginePct := make(map[string]float64)
	seen := make(map[string]bool) // drm-client-id
	engines := make(map[string]map[string]fdEngineSample)
	var vramKiB uint64
	for _, fd := range fds {
		if fd.pci != "" && fd.pci != g.pci {
			continue
		}
		if fd.pci == "" && multiGPU {
			continue
		}
		inUse = true
		// dup'd and inherited fds share a client id; count each client once
		client := fd.kv["drm-client-id"]
		if client != "" {
			if seen[client] {
				continue
			}
			seen[client] = true
		}
		vramKiB += fdInfoVRAMKiB(fd.kv)
		if client != "" {
			engines[client] = fdInfoEngines(fd.kv, g.engines[client], now, enginePct)
		}
	}
	// clients that went away are dropped
	g.engines = engines

	for _, pct := range enginePct {
		util, utilOK = max(util, pct), true
	}
	return min(util, 100), utilOK, float64(vramKiB) * 1024, vramKiB > 0, inUse
}

// fdInfoVRAMKiB returns the VRAM a client allocated (drm-total-vram*), or
// the resident VRAM (drm-resident-vram*) when total is not reported.
func fdInfoVRAMKiB(kv map[string]string) uint64 {
	var total, resident uint64
	for k, v := range kv {
		var dst *uint64
		switch {
		case strings.HasPrefix(k, "drm-total-vram"):
			dst = &total
		case strings.HasPrefix(k, "drm-resident-vram"):
			dst = &resident
		default:
			continue
		}
		if kib, ok := parseSizeKiB(v); ok {
			*dst += kib
		}
	}
	if total > 0 {
		return total
	}
	return resident
}

// parseSizeKiB parses fdinfo memory values: "N KiB", "N MiB", "N GiB" or
// plain bytes.
func parseSizeKiB(v string) (uint64, bool) {
	fields := strings.Fields(v)
	if len(fields) == 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, false
	}
	if len(fields) == 1 {
		return n / 1024, true
	}
	switch strings.ToUpper(fields[1]) {
	case "B":
		return n / 1024, true
	case "KIB":
		return n, true
	case "MIB":
		return n * 1024, true
	case "GIB":
		return n * 1024 * 1024, true
	}
	return 0, false
}

// fdInfoEngines reads one client's engine counters, adds each engine's
// utilization since prev to pct, and returns the counters for the next
// poll. It handles the cycles format (drm-cycles-*, drm-total-cycles-*) and
// the older nanoseconds format (drm-engine-<name>: N ns).
//
// Per the DRM usage stats ABI, a group of identical engines reports its
// size as drm-engine-capacity-<name> and its busy time summed over all of
// them, and a counter may briefly go backwards, in which case the previous,
// larger value is kept until it catches up.
func fdInfoEngines(kv map[string]string, prev map[string]fdEngineSample, now time.Time, pct map[string]float64) map[string]fdEngineSample {
	cur := make(map[string]fdEngineSample)
	for k, v := range kv {
		var engine string
		var set func(*fdEngineSample, uint64)
		switch {
		case strings.HasPrefix(k, "drm-engine-capacity-"):
			engine = strings.TrimPrefix(k, "drm-engine-capacity-")
			set = func(s *fdEngineSample, n uint64) { s.capacity = n }
		case strings.HasPrefix(k, "drm-cycles-"):
			engine = strings.TrimPrefix(k, "drm-cycles-")
			set = func(s *fdEngineSample, n uint64) { s.cycles = n }
		case strings.HasPrefix(k, "drm-total-cycles-"):
			engine = strings.TrimPrefix(k, "drm-total-cycles-")
			set = func(s *fdEngineSample, n uint64) { s.totalCycles = n }
		case strings.HasPrefix(k, "drm-engine-") && strings.HasSuffix(v, "ns"):
			engine = strings.TrimPrefix(k, "drm-engine-")
			v = strings.Fields(v)[0]
			set = func(s *fdEngineSample, n uint64) { s.ns = n }
		default:
			continue
		}
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		s := cur[engine]
		set(&s, n)
		cur[engine] = s
	}

	for engine, s := range cur {
		s.at = now
		capacity := float64(max(1, s.capacity))
		p, ok := prev[engine]
		switch {
		case !ok:
			// the first sample only seeds the counters
		case s.cycles < p.cycles || s.ns < p.ns:
			s = p // went backwards: keep the larger values and their time
		case s.totalCycles > p.totalCycles:
			pct[engine] += float64(s.cycles-p.cycles) / float64(s.totalCycles-p.totalCycles) / capacity * 100
		case s.totalCycles == 0 && now.After(p.at):
			pct[engine] += float64(s.ns-p.ns) / (now.Sub(p.at).Seconds() * 1e9) / capacity * 100
		}
		cur[engine] = s
	}
	return cur
}

func parseFdInfo(path string) map[string]string {
	f, err := os.Open(path) // #nosec G304 -- sysfs/hwmon paths derived from /sys/class, not request input
	if err != nil {
		return nil
	}
	defer f.Close()

	kv := make(map[string]string)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if i := strings.IndexByte(line, ':'); i > 0 {
			kv[strings.TrimSpace(line[:i])] = strings.TrimSpace(line[i+1:])
		}
	}
	return kv
}

// gpuName returns the card's name: its AMD marketing name from amdgpu.ids,
// else its pci.ids name, else the driver and device ID, e.g.
// "AMD amdgpu 0x7551".
func (s *Sysfs) gpuName(devPath, driver string) string {
	vendor := strings.ToLower(readString(filepath.Join(devPath, "vendor")))
	device := strings.ToLower(readString(filepath.Join(devPath, "device")))
	brand := "GPU"
	switch vendor {
	case "0x8086":
		brand = "Intel"
	case "0x1002":
		brand = "AMD"
	case "0x10de":
		brand = "NVIDIA"
	}
	if device == "" {
		return brand + " " + driver
	}

	if vendor == "0x1002" {
		revision := strings.ToLower(readString(filepath.Join(devPath, "revision")))
		if name := amdgpuMarketingName(s.amdgpuIDs, strings.TrimPrefix(device, "0x"), strings.TrimPrefix(revision, "0x")); name != "" {
			return name
		}
	}
	if name := pciDeviceName(s.pciIDs, strings.TrimPrefix(vendor, "0x"), strings.TrimPrefix(device, "0x")); name != "" {
		return brand + " " + name
	}
	return brand + " " + driver + " " + device
}

// isAMDAPU reports whether an amdgpu card is an APU. Kernels with the uma
// directory (carveout settings) only create it for APUs. Otherwise amdgpu
// hides mem_info_vram_vendor on cards without VRAM chips and board_info on
// APUs; both missing means an APU. Requiring both keeps a discrete card from
// being counted as one, which would add system memory to its VRAM.
func isAMDAPU(devPath string) bool {
	if fi, err := os.Stat(filepath.Join(devPath, "uma")); err == nil && fi.IsDir() {
		return true
	}
	_, vendorErr := os.Stat(filepath.Join(devPath, "mem_info_vram_vendor"))
	_, boardErr := os.Stat(filepath.Join(devPath, "board_info"))
	return os.IsNotExist(vendorErr) && os.IsNotExist(boardErr)
}

// largestBar returns the size in bytes of the largest PCI BAR of at least
// 1 GiB, which is the VRAM BAR on a discrete card with resizable BAR, or 0.
func largestBar(resourcePath string) float64 {
	f, err := os.Open(resourcePath) // #nosec G304 -- sysfs/hwmon paths derived from /sys/class, not request input
	if err != nil {
		return 0
	}
	defer f.Close()

	var best uint64
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		start, err1 := strconv.ParseUint(fields[0], 0, 64)
		end, err2 := strconv.ParseUint(fields[1], 0, 64)
		if err1 != nil || err2 != nil || start == 0 || end <= start {
			continue
		}
		best = max(best, end-start+1)
	}
	if best >= minVRAMBarBytes {
		return float64(best)
	}
	return 0
}

func labelHasPrefix(label string, prefixes ...string) bool {
	if label == "" {
		return false
	}
	for _, p := range prefixes {
		if strings.HasPrefix(label, p) {
			return true
		}
	}
	return false
}

func readString(path string) string {
	b, err := os.ReadFile(path) // #nosec G304 -- sysfs/hwmon paths derived from /sys/class, not request input
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readInt(path string) (int64, bool) {
	s, _, _ := strings.Cut(readString(path), " ")
	n, err := strconv.ParseInt(s, 0, 64)
	return n, err == nil
}

func readUint(path string) (uint64, bool) {
	s, _, _ := strings.Cut(readString(path), " ")
	n, err := strconv.ParseUint(s, 0, 64)
	return n, err == nil
}

func firstGlob(pattern string) string {
	matches, _ := filepath.Glob(pattern)
	if len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	return matches[0]
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
