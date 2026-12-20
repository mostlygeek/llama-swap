package config

import (
	"fmt"
	"gopkg.in/yaml.v3"
	"path/filepath"
	"regexp"
	"strings"
)

// ModelManagerConfig configures the built-in model manager: Hugging Face
// search, GGUF memory estimates, downloads into allowed directories and
// registration of new models from a template. It is off unless enabled and at
// least one manager key is set; the manager API answers 403 otherwise.
type ModelManagerConfig struct {
	Enabled bool `yaml:"enabled"`

	// APIKeys are required for every /api/manager request (X-Manager-Key),
	// independently of the global apiKeys, so inference clients that send no
	// key keep working while management stays locked.
	APIKeys []string `yaml:"apiKeys"`

	// Dirs are the only places downloads may be written to. Files land in
	// <path>/<org>/<repo>/<file>.
	Dirs []ModelManagerDir `yaml:"dirs"`

	// HFTokenFile optionally holds a Hugging Face token (never returned).
	HFTokenFile string `yaml:"hfTokenFile"`
	// AuditLog is a JSONL file recording every manager action.
	AuditLog string `yaml:"auditLog"`

	// VRAMGiB and RAMGiB size the "fits" traffic light; 0 uses the GPU
	// memory and host RAM detected at start.
	VRAMGiB float64 `yaml:"vramGiB"`
	RAMGiB  float64 `yaml:"ramGiB"`
	// FreeMarginPercent of a disk must stay free after a download.
	FreeMarginPercent float64 `yaml:"freeMarginPercent"`
	DownloadLimitMBps float64 `yaml:"downloadLimitMBps"`

	Templates map[string]ModelManagerTemplate `yaml:"templates"`
	// AllowedFlags are the only extra llama-server flags a registration may add.
	AllowedFlags []string `yaml:"allowedFlags"`
}

type ModelManagerDir struct {
	ID    string `yaml:"id" json:"id"`
	Path  string `yaml:"path" json:"path"`
	Label string `yaml:"label" json:"label"`
	Kind  string `yaml:"kind,omitempty" json:"kind,omitempty"`
}

// ModelManagerTemplate turns a downloaded GGUF into a models entry:
// cmd = <Cmd> --model <file> -c <ctx> -ctk <kv> -ctv <kv> [--mmproj <file>] [extra...]
type ModelManagerTemplate struct {
	Cmd        string   `yaml:"cmd" json:"cmd"`
	Group      string   `yaml:"group" json:"group"`
	TTL        int      `yaml:"ttl" json:"ttl"`
	DefaultCtx int      `yaml:"defaultCtx" json:"defaultCtx"`
	MaxCtx     int      `yaml:"maxCtx" json:"maxCtx"`
	KVTypes    []string `yaml:"kvTypes" json:"kvTypes"`
}

func (t *ModelManagerTemplate) UnmarshalYAML(node *yaml.Node) error {
	type plain ModelManagerTemplate
	v := plain{TTL: 600}
	if err := node.Decode(&v); err != nil {
		return err
	}
	*t = ModelManagerTemplate(v)
	return nil
}

var managerIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Active reports whether the manager API should serve requests.
func (m ModelManagerConfig) Active() bool {
	if !m.Enabled {
		return false
	}
	for _, k := range m.APIKeys {
		if strings.TrimSpace(k) != "" {
			return true
		}
	}
	return false
}

// WithDefaults fills optional values.
func (m ModelManagerConfig) WithDefaults() ModelManagerConfig {
	if m.AllowedFlags == nil {
		m.AllowedFlags = []string{"--reasoning", "--reasoning-budget", "-np", "--temp", "--top-p",
			"--top-k", "--min-p", "--repeat-penalty", "--presence-penalty", "--chat-template",
			"--spec-type", "--spec-draft-n-max", "--override-tensor", "-ot", "--no-mmproj-offload"}
	}
	for name, t := range m.Templates {
		if t.DefaultCtx == 0 {
			t.DefaultCtx = 16384
			if t.MaxCtx > 0 {
				t.DefaultCtx = min(t.DefaultCtx, t.MaxCtx)
			}
		}
		if t.MaxCtx == 0 {
			t.MaxCtx = 262144
		}
		if len(t.KVTypes) == 0 {
			t.KVTypes = []string{"q8_0", "f16", "q4_0"}
		}

		m.Templates[name] = t
	}
	return m
}

// Validate checks the static shape when the manager is enabled.
func (m ModelManagerConfig) Validate() error {
	if !m.Enabled {
		return nil
	}
	seen := map[string]bool{}
	for _, d := range m.Dirs {
		if !managerIDRe.MatchString(d.ID) || seen[d.ID] {
			return fmt.Errorf("modelManager.dirs: invalid or duplicate id %q", d.ID)
		}
		seen[d.ID] = true
		if !filepath.IsAbs(d.Path) {
			return fmt.Errorf("modelManager.dirs[%s]: path must be absolute", d.ID)
		}
	}
	for name, t := range m.Templates {
		if !managerIDRe.MatchString(name) {
			return fmt.Errorf("modelManager.templates: invalid name %q", name)
		}
		if t.TTL < 0 || t.MaxCtx < 512 || t.DefaultCtx < 512 || t.DefaultCtx > t.MaxCtx {
			return fmt.Errorf("invalid template timeout or context for %s", name)
		}
		if strings.TrimSpace(t.Cmd) == "" || t.Group == "" {
			return fmt.Errorf("modelManager.templates[%s]: cmd and group are required", name)
		}
	}
	return nil
}
