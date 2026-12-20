package config

import (
	"strings"
	"testing"
	"time"
)

// TestConfig_UISession pins ui.session: its defaults, durations, the values
// it refuses, and that it is left out of nothing else.
func TestConfig_UISession(t *testing.T) {
	load := func(session string) (Config, error) {
		return LoadConfigFromReader(strings.NewReader("ui:\n  session:\n" + session))
	}

	cfg, err := LoadConfigFromReader(strings.NewReader("apiKeys: [k]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.UI.Session.EffectiveTTL(); got != DefaultUISessionTTL {
		t.Errorf("default ttl = %s, want %s", got, DefaultUISessionTTL)
	}
	if got := cfg.UI.Session.EffectiveMaxLifetime(); got != DefaultUISessionMaxLifetime {
		t.Errorf("default maxLifetime = %s, want %s", got, DefaultUISessionMaxLifetime)
	}

	cfg, err = load("    ttl: 90m\n    maxLifetime: 0s\n    secret: 0123456789abcdef0123456789abcdef\n")
	if err != nil {
		t.Fatalf("valid ui.session: %v", err)
	}
	if cfg.UI.Session.EffectiveTTL() != 90*time.Minute || cfg.UI.Session.EffectiveMaxLifetime() != 0 {
		t.Errorf("ttl = %s, maxLifetime = %s; want 90m and no cap", cfg.UI.Session.EffectiveTTL(), cfg.UI.Session.EffectiveMaxLifetime())
	}
	if _, err := load("    ttl: 5m\n    maxLifetime: 5m\n"); err != nil {
		t.Errorf("the 5m floor itself: %v", err)
	}

	for name, c := range map[string]struct{ session, want string }{
		"negative ttl":                      {"    ttl: -1h\n", "ui.session.ttl must be 0s, to turn the idle timeout off, or at least 5m0s"},
		"ttl under a renewal":               {"    ttl: 30s\n", "ui.session.ttl must be 0s, to turn the idle timeout off, or at least 5m0s"},
		"ttl just under the floor":          {"    ttl: 4m59s\n", "ui.session.ttl must be 0s"},
		"negative maxLifetime":              {"    maxLifetime: -1h\n", "ui.session.maxLifetime must be 0s, to remove the cap, or at least 5m0s"},
		"short maxLifetime":                 {"    ttl: 0s\n    maxLifetime: 1m\n", "ui.session.maxLifetime must be 0s"},
		"maxLifetime shorter":               {"    ttl: 2h\n    maxLifetime: 1h\n", "is shorter than ttl (2h0m0s); lower ttl, raise maxLifetime, or set maxLifetime to 0s for no cap"},
		"maxLifetime under the default ttl": {"    maxLifetime: 1h\n", "is shorter than ttl"},
		"empty secret":                      {"    secret: \"\"\n", "ui.session.secret is empty; leave it out for a random key per start"},
		"short secret":                      {"    secret: too-short\n", "ui.session.secret must be at least 32 characters"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := load(c.session); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want one saying %q", err, c.want)
			}
		})
	}
}
