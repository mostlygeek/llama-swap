package config

import (
	"strings"
	"testing"
)

func TestConfig_ManagerTemplatePort(t *testing.T) {
	const raw = `macros:
  server-p40: /bin/false --port ${PORT} --load-mode none
models:
  fake:
    cmd: ${server-p40}
modelManager:
  enabled: true
  templates:
    p40:
      cmd: ${server-p40} --lazy-mode off
      group: large
`
	cfg, err := LoadConfigFromReader(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg.ModelManager.Templates["p40"].Cmd, "${PORT}") {
		t.Fatal("template needs a port placeholder until registration")
	}
	for _, invalid := range []string{
		strings.Replace(raw, "group: large", "group: ${PORT}", 1),
		strings.Replace(raw, "--lazy-mode off", "${UNKNOWN}", 1),
	} {
		if _, err := LoadConfigFromReader(strings.NewReader(invalid)); err == nil {
			t.Fatal("unexpected unresolved macro accepted")
		}
	}
}
