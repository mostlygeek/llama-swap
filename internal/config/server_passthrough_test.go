package config

import (
	"strings"
	"testing"
)

func TestConfig_ServerPassthroughPrefixes(t *testing.T) {
	for _, tc := range []struct {
		name, a, b string
		valid      bool
	}{
		{"separate defaults", "vllm:default", "llamacpp:default", true},
		{"shared prefix", "vllm:default", "vllm", true},
		{"no default", "custom", "custom", true},
		{"duplicate default", "vllm:default", "vllm:default", false},
		{"reserved api", "api", "", false},
		{"reserved v1", "v1", "", false},
		{"reserved ui", "ui", "", false},
		{"slash", "nested/path", "", false},
		{"option", "vllm:wrong", "", false},
		{"empty name", ":default", "", false},
		{"uppercase", "VLLM", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yaml := "models:\n  a:\n    cmd: echo test\n    proxy: http://localhost:1\n    serverPassthroughPrefix: \"" + tc.a + "\"\n  b:\n    cmd: echo test\n    proxy: http://localhost:2\n    serverPassthroughPrefix: \"" + tc.b + "\"\n"
			cfg, err := LoadConfigFromReader(strings.NewReader(yaml))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
			if tc.valid && tc.a == "vllm:default" && cfg.ServerPassthroughs()["vllm"].DefaultModel != "a" {
				t.Fatal("default not resolved")
			}
		})
	}
}
