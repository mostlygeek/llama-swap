package config

import (
	"os"
	"sort"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestConfig_ExampleModelTimeoutsMatchDefaults checks that every model
// `timeouts` block in docs/config.example.yaml, which says "defaults shown
// below", sets each key to the loader's default.
func TestConfig_ExampleModelTimeoutsMatchDefaults(t *testing.T) {
	data, err := os.ReadFile("../../docs/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models map[string]struct {
			Timeouts map[string]int `yaml:"timeouts"`
		} `yaml:"models"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}

	// The defaults of a model that sets no timeouts, keyed by YAML name.
	var model ModelConfig
	if err := yaml.Unmarshal([]byte("cmd: x\n"), &model); err != nil {
		t.Fatal(err)
	}
	raw, err := yaml.Marshal(model.Timeouts)
	if err != nil {
		t.Fatal(err)
	}
	var defaults map[string]int
	if err := yaml.Unmarshal(raw, &defaults); err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(doc.Models))
	for name := range doc.Models {
		names = append(names, name)
	}
	sort.Strings(names)

	found := 0
	for _, name := range names {
		timeouts := doc.Models[name].Timeouts
		if timeouts == nil {
			continue
		}
		found++
		keys := make([]string, 0, len(timeouts))
		for key := range timeouts {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			want, ok := defaults[key]
			if !ok {
				t.Errorf("model %q: unknown timeouts key %q", name, key)
				continue
			}
			if got := timeouts[key]; got != want {
				t.Errorf("model %q: %s = %d, want %d", name, key, got, want)
			}
		}
	}
	if found == 0 {
		t.Fatal("no model in docs/config.example.yaml has a timeouts block")
	}
}
