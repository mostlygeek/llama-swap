package config

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// MinPerformanceEvery is the shortest allowed interval for performance.every
// and for a monitor's own every setting.
const MinPerformanceEvery = 5 * time.Second

// Names of the monitors that can be used in performance.monitors.
const (
	MonitorSysmon    = "sysmon"
	MonitorNvidiaSmi = "nvidia-smi"
	MonitorRocmSmi   = "rocm-smi"
	MonitorLactd     = "lactd"
	MonitorMactop    = "mactop"
	MonitorIoreg     = "ioreg"
	MonitorD3dkmt    = "d3dkmt"
	MonitorSysfs     = "sysfs"
	MonitorXpuSmi    = "xpu-smi"
	MonitorDmon      = "dmon"

	// MonitorTestdataSmi simulates GPUs, for testing without hardware.
	MonitorTestdataSmi = "testdata-smi"
)

// monitorSettings maps a monitor name to a constructor for its zero value
// settings. The `use` value of a performance.monitors entry picks the settings
// type its `settings` block is decoded into.
var monitorSettings = map[string]func() MonitorSettings{
	MonitorSysmon:    func() MonitorSettings { return &SysmonSettings{} },
	MonitorNvidiaSmi: func() MonitorSettings { return &NvidiaSmiSettings{} },
	MonitorRocmSmi:   func() MonitorSettings { return &RocmSmiSettings{} },
	MonitorLactd:     func() MonitorSettings { return &LactdSettings{} },
	MonitorMactop:    func() MonitorSettings { return &MactopSettings{} },
	MonitorIoreg:     func() MonitorSettings { return &IoregSettings{} },
	MonitorD3dkmt:    func() MonitorSettings { return &D3dkmtSettings{} },
	MonitorSysfs:     func() MonitorSettings { return &SysfsSettings{} },
	MonitorXpuSmi:    func() MonitorSettings { return &XpuSmiSettings{} },
	MonitorDmon:      func() MonitorSettings { return &DmonSettings{} },

	MonitorTestdataSmi: func() MonitorSettings { return &TestdataSmiSettings{} },
}

// MonitorNames returns the names accepted by `use`, sorted.
func MonitorNames() []string {
	names := make([]string, 0, len(monitorSettings))
	for name := range monitorSettings {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// PerformanceConfig holds configuration for system performance monitoring
type PerformanceConfig struct {
	// Disabled turns off all performance monitoring.
	Disabled bool `yaml:"disabled"`

	// Every is how often a snapshot of the latest readings is stored. It is
	// also the default polling interval for every monitor.
	Every time.Duration `yaml:"every"`

	// DisableIdlePause keeps monitors running while no model is loaded. By
	// default they pause, so idle GPUs can power down. A monitor can
	// override it in its settings, and monitors that do not touch GPUs,
	// such as sysmon, never pause unless their own setting says so.
	DisableIdlePause bool `yaml:"disableIdlePause"`

	// Monitors lists the monitors to run. Empty means auto detect. When two
	// monitors report the same metric for the same device the later one in
	// the list wins.
	Monitors []MonitorConfig `yaml:"monitors"`
}

// MonitorConfig is one entry of performance.monitors: the monitor to `use`
// and its `settings`.
type MonitorConfig struct {
	Use string `yaml:"use"`

	// Settings is never nil after decoding. Its concrete type depends on Use,
	// e.g. *NvidiaSmiSettings for nvidia-smi.
	Settings MonitorSettings `yaml:"settings"`
}

// MonitorSettings is implemented by every monitor's settings type.
type MonitorSettings interface {
	Common() MonitorCommon
}

// MonitorCommon holds the settings every monitor accepts. They override the
// global performance values for that monitor.
type MonitorCommon struct {
	// Every overrides performance.every as this monitor's polling interval.
	// Zero uses the global value.
	Every time.Duration `yaml:"every"`

	// DisableIdlePause overrides performance.disableIdlePause. Nil uses the
	// monitor's default, normally the global value; see
	// MonitorRequiresActiveModel.
	DisableIdlePause *bool `yaml:"disableIdlePause"`
}

func (c MonitorCommon) Common() MonitorCommon { return c }

// SysmonSettings configures the CPU, RAM, swap, load average and network
// monitor.
type SysmonSettings struct {
	MonitorCommon `yaml:",inline"`
}

// NvidiaSmiSettings configures the nvidia-smi monitor.
type NvidiaSmiSettings struct {
	MonitorCommon `yaml:",inline"`

	// Path to the nvidia-smi binary. Empty looks it up in PATH.
	Path string `yaml:"path"`
}

// RocmSmiSettings configures the rocm-smi monitor.
type RocmSmiSettings struct {
	MonitorCommon `yaml:",inline"`

	// Path to the rocm-smi binary. Empty looks it up in PATH.
	Path string `yaml:"path"`
}

// LactdSettings configures the LACT daemon monitor.
type LactdSettings struct {
	MonitorCommon `yaml:",inline"`

	// Socket is the path to the LACT daemon socket. Empty uses
	// $LACT_DAEMON_SOCKET_PATH, /run/lactd.sock, then /run/user/<uid>/lactd.sock.
	Socket string `yaml:"socket"`
}

// MactopSettings configures the mactop monitor (macOS).
type MactopSettings struct {
	MonitorCommon `yaml:",inline"`

	// Path to the mactop binary. Empty looks it up in PATH.
	Path string `yaml:"path"`
}

// IoregSettings configures the ioreg monitor (macOS).
type IoregSettings struct {
	MonitorCommon `yaml:",inline"`
}

// D3dkmtSettings configures the D3DKMT monitor (Windows).
type D3dkmtSettings struct {
	MonitorCommon `yaml:",inline"`
}

// SysfsSettings configures the Linux sysfs monitor, which reads GPU stats
// from the kernel without vendor tools.
type SysfsSettings struct {
	MonitorCommon `yaml:",inline"`
}

// XpuSmiSettings configures the Intel xpu-smi monitor.
type XpuSmiSettings struct {
	MonitorCommon `yaml:",inline"`

	// Path to the xpu-smi binary. Empty looks it up in PATH.
	Path string `yaml:"path"`
}

// DmonSettings configures the dmon monitor, which reads per-GPU PCIe rx/tx
// throughput and the negotiated PCIe link ceiling from `nvidia-smi dmon -s t`.
type DmonSettings struct {
	MonitorCommon `yaml:",inline"`

	// Path to the nvidia-smi binary. Empty looks it up in PATH.
	Path string `yaml:"path"`
}

// TestdataSmiSettings configures the testdata-smi monitor, which simulates
// GPUs running inference so the Performance page can be tested without GPU
// hardware.
type TestdataSmiSettings struct {
	MonitorCommon `yaml:",inline"`

	// GPUs is how many GPUs to simulate, 1 to 16. Zero means 1.
	GPUs int `yaml:"gpus"`

	// Name is the GPUs' name. Empty uses "Testdata GPU".
	Name string `yaml:"name"`

	// VRAM is each GPU's memory in GiB. Zero means 24.
	VRAM float64 `yaml:"vramGiB"`

	// Scenario is the simulated workload: idle, single (a model on GPU 0),
	// split (one model across all GPUs) or mixed (a model per GPU). Empty
	// means single.
	Scenario string `yaml:"scenario"`

	// Omit lists GPU metrics to leave out, e.g. gpu.fan, to test GPUs that
	// do not report everything.
	Omit []string `yaml:"omit"`

	// Backfill fills the last hour of history at start. Nil means true.
	Backfill *bool `yaml:"backfill"`

	// Seed changes the simulated workload.
	Seed int64 `yaml:"seed"`
}

func (p *PerformanceConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type rawPerformanceConfig PerformanceConfig
	defaults := rawPerformanceConfig{
		Every: 5 * time.Second,
	}

	if err := unmarshal(&defaults); err != nil {
		return err
	}

	*p = PerformanceConfig(defaults)
	return nil
}

// UnmarshalYAML decodes `use` first, then decodes `settings` into the
// settings type of that monitor. Unknown monitors and settings keys the
// monitor does not have are errors.
func (m *MonitorConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a monitor must be a mapping with a `use` key", node.Line)
	}

	var use string
	var settingsNode *yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		switch key.Value {
		case "use":
			if err := value.Decode(&use); err != nil {
				return err
			}
		case "settings":
			settingsNode = value
		default:
			return fmt.Errorf("line %d: unknown monitor key %q, expected `use` or `settings`", key.Line, key.Value)
		}
	}

	use = strings.TrimSpace(use)
	if use == "" {
		return fmt.Errorf("line %d: monitor is missing `use`", node.Line)
	}

	newSettings, ok := monitorSettings[use]
	if !ok {
		return fmt.Errorf("line %d: unknown monitor %q, valid monitors are: %s",
			node.Line, use, strings.Join(MonitorNames(), ", "))
	}

	settings := newSettings()
	if settingsNode != nil && !(settingsNode.Kind == yaml.ScalarNode && settingsNode.Tag == "!!null") {
		if err := decodeStrict(settingsNode, settings); err != nil {
			return fmt.Errorf("line %d: invalid settings for monitor %q: %w", settingsNode.Line, use, err)
		}
	}

	m.Use = use
	m.Settings = settings
	return nil
}

// decodeStrict decodes node into out and fails on keys out does not have.
// yaml.Node.Decode has no strict mode, so the node is encoded back to text
// and read with a strict decoder.
func decodeStrict(node *yaml.Node, out any) error {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(node); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	dec := yaml.NewDecoder(&buf)
	dec.KnownFields(true)
	return dec.Decode(out)
}

// Validate checks the PerformanceConfig values and returns an error if invalid
func (p *PerformanceConfig) Validate() error {
	if p.Every < MinPerformanceEvery {
		return fmt.Errorf("every must be at least %s, got %v", MinPerformanceEvery, p.Every)
	}

	seen := make(map[string]bool, len(p.Monitors))
	for i, m := range p.Monitors {
		if seen[m.Use] {
			return fmt.Errorf("monitors[%d]: monitor %q is listed more than once", i, m.Use)
		}
		seen[m.Use] = true

		if m.Settings == nil {
			return fmt.Errorf("monitors[%d]: monitor %q has no settings", i, m.Use)
		}
		if every := m.Settings.Common().Every; every != 0 && every < MinPerformanceEvery {
			return fmt.Errorf("monitors[%d]: %s every must be at least %s, got %v", i, m.Use, MinPerformanceEvery, every)
		}
	}
	return nil
}

// NewMonitorConfig returns a MonitorConfig for the named monitor with zero
// value settings. It is used to build the monitor list in auto mode.
func NewMonitorConfig(use string) (MonitorConfig, error) {
	newSettings, ok := monitorSettings[use]
	if !ok {
		return MonitorConfig{}, fmt.Errorf("unknown monitor %q", use)
	}
	return MonitorConfig{Use: use, Settings: newSettings()}, nil
}

// MonitorEvery returns the polling interval for m: its own every setting, or
// the global one. Monitors use it to pick their interval.
func (p PerformanceConfig) MonitorEvery(m MonitorConfig) time.Duration {
	if m.Settings != nil {
		if every := m.Settings.Common().Every; every > 0 {
			return every
		}
	}
	return p.Every
}

// MonitorRequiresActiveModel reports whether m only runs while a model is
// loaded, i.e. pauses while idle: unless its own disableIdlePause setting,
// or else the global one, is true. This is the usual rule; monitors decide
// for themselves and most use it, but one that never wakes a GPU, such as
// sysmon, ignores the global value.
func (p PerformanceConfig) MonitorRequiresActiveModel(m MonitorConfig) bool {
	if m.Settings != nil {
		if d := m.Settings.Common().DisableIdlePause; d != nil {
			return !*d
		}
	}
	return !p.DisableIdlePause
}
