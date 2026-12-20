package modelmanager

import (
	"math"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/shirou/gopsutil/v4/mem"
)

// SetHardware gives the manager the snapshot taken at start; nil if unknown.
// Startup holds the command-line flags llama-swap started with. They are
// shown read-only: changing them needs a restart of the process.
type Startup struct {
	Config        string `json:"config"`
	ConfigDir     string `json:"configDir"`
	Listen        string `json:"listen"`
	TLSCertFile   string `json:"tlsCertFile"`
	TLSKeyFile    string `json:"tlsKeyFile"`
	ListenTailcat string `json:"listenTailcat"`
	WatchConfig   bool   `json:"watchConfig"`
}

func (m *Manager) SetStartup(s Startup) {
	m.mu.Lock()
	m.startup = s
	m.mu.Unlock()
}

func (m *Manager) SetHardware(s *hw.HardwareSnapshot) {
	var total uint64
	if vm, err := mem.VirtualMemory(); err == nil {
		total = hw.LimitedMemory(vm.Total)
	}
	m.mu.Lock()
	m.hardware, m.memTotal = s, total
	m.mu.Unlock()
}

type detected struct {
	VRAMGiB     float64       `json:"vramGiB"`
	RAMGiB      float64       `json:"ramGiB"`
	RAMUsedGiB  float64       `json:"ramUsedGiB"`
	RAMCacheGiB float64       `json:"ramCacheGiB"`
	GPU         string        `json:"gpu"`
	GPUs        []detectedGPU `json:"gpus"`
}

type detectedGPU struct {
	Index   int    `json:"index"`
	UUID    string `json:"uuid"`
	Name    string `json:"name"`
	VRAMMiB int64  `json:"vramMiB"`
}

// detected returns the largest dedicated GPU memory (templates target one
// GPU) and the host RAM available to this process.
func (m *Manager) detected() detected {
	m.mu.RLock()
	s, total := m.hardware, m.memTotal
	m.mu.RUnlock()
	var d detected
	if s == nil {
		d.RAMGiB = math.Round(float64(total)/gib*10) / 10
		return d
	}
	// The snapshot reports installed memory; inside an LXC container the
	// limit only shows in the memory total the kernel (lxcfs) reports.
	ram := s.Memory.CapacityBytes
	if total > 0 && (ram == 0 || total < ram) {
		ram = total
	}
	d.RAMGiB = math.Round(float64(ram)/gib*10) / 10
	if vm, err := mem.VirtualMemory(); err == nil {
		d.RAMUsedGiB = math.Round(float64(vm.Used)/gib*10) / 10
		d.RAMCacheGiB = math.Round(float64(vm.Cached)/gib*10) / 10
	}
	for _, a := range s.Accelerators {
		if a.Memory.Kind != "dedicated" || a.Memory.CapacityBytes == nil {
			continue
		}
		if a.Kind == "gpu" && a.UUID != "" {
			name := "GPU"
			if a.Model != nil && *a.Model != "" {
				name = *a.Model
			}
			d.GPUs = append(d.GPUs, detectedGPU{Index: a.Index, UUID: a.UUID, Name: name, VRAMMiB: int64(*a.Memory.CapacityBytes / (1024 * 1024))})
		}
		if v := float64(*a.Memory.CapacityBytes) / gib; v > d.VRAMGiB {
			d.VRAMGiB = v
			d.GPU = ""
			if a.Model != nil {
				d.GPU = *a.Model
			}
		}
	}
	return d
}

// limits returns the VRAM and RAM the estimate checks against: the config
// value when set, otherwise what was detected.
func (m *Manager) limits(mm config.ModelManagerConfig) (vram, ram float64, vramSrc, ramSrc string) {
	d := m.detected()
	vram, vramSrc = mm.VRAMGiB, "config"
	if vram <= 0 {
		vram, vramSrc = d.VRAMGiB, "detected"
	}
	ram, ramSrc = mm.RAMGiB, "config"
	if ram <= 0 {
		ram, ramSrc = d.RAMGiB, "detected"
	}
	return
}

// MemoryLimits are the VRAM and RAM limits the manager plans with, for the
// Hardware page: from modelManager.vramGiB/ramGiB, or detected when unset.
func (m *Manager) MemoryLimits() map[string]any {
	cfg, _ := m.state()
	vram, ram, vramSrc, ramSrc := m.limits(cfg.ModelManager)
	return map[string]any{"vramGiB": vram, "ramGiB": ram, "vramSource": vramSrc, "ramSource": ramSrc}
}
