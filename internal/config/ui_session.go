package config

import (
	"fmt"
	"time"
)

// Default browser session lengths, used when ui.session leaves them out.
const (
	DefaultUISessionTTL         = 7 * 24 * time.Hour
	DefaultUISessionMaxLifetime = 30 * 24 * time.Hour
)

// MinUISessionSecretLength is the shortest ui.session.secret accepted.
const MinUISessionSecretLength = 32

// MinUISessionDuration is the shortest ttl or maxLifetime accepted, other
// than 0s. The UI renews a session at most once a minute, so a shorter ttl
// would sign out someone using it.
const MinUISessionDuration = 5 * time.Minute

// UISessionConfig controls the browser session the UI signs in to. It stays
// out of the JSON the UI is sent, since it holds the secret.
type UISessionConfig struct {
	// TTL is how long a session lasts without being used. Using the UI
	// renews it. Nil means DefaultUISessionTTL, and 0 no idle timeout.
	TTL *time.Duration `yaml:"ttl"`

	// MaxLifetime caps a session, renewals included, from sign-in. Nil
	// means DefaultUISessionMaxLifetime, and 0 no cap.
	MaxLifetime *time.Duration `yaml:"maxLifetime"`

	// Secret seals the session cookie, so sessions survive a restart and
	// instances sharing it share a sign-in. Nil means a random key per start,
	// which signs everyone out on a restart. It is a pointer so that an empty
	// value, such as an env macro whose variable is set but empty, is an
	// error rather than quietly meaning no secret.
	Secret *string `yaml:"secret"`
}

// EffectiveTTL returns the idle timeout as it applies; 0 means none.
func (c UISessionConfig) EffectiveTTL() time.Duration {
	if c.TTL == nil {
		return DefaultUISessionTTL
	}
	return *c.TTL
}

// EffectiveMaxLifetime returns the lifetime cap as it applies; 0 means none.
func (c UISessionConfig) EffectiveMaxLifetime() time.Duration {
	if c.MaxLifetime == nil {
		return DefaultUISessionMaxLifetime
	}
	return *c.MaxLifetime
}

// Validate reports ui.session settings that cannot work.
func (c UISessionConfig) Validate() error {
	ttl, maxLifetime := c.EffectiveTTL(), c.EffectiveMaxLifetime()
	if ttl < 0 || (ttl > 0 && ttl < MinUISessionDuration) {
		return fmt.Errorf("ttl must be 0s, to turn the idle timeout off, or at least %s: the UI renews a session at most once a minute", MinUISessionDuration)
	}
	if maxLifetime < 0 || (maxLifetime > 0 && maxLifetime < MinUISessionDuration) {
		return fmt.Errorf("maxLifetime must be 0s, to remove the cap, or at least %s", MinUISessionDuration)
	}
	if ttl > 0 && maxLifetime > 0 && maxLifetime < ttl {
		return fmt.Errorf("maxLifetime (%s) is shorter than ttl (%s); lower ttl, raise maxLifetime, or set maxLifetime to 0s for no cap", maxLifetime, ttl)
	}
	if c.Secret != nil && *c.Secret == "" {
		return fmt.Errorf("secret is empty; leave it out for a random key per start, or set at least %d characters", MinUISessionSecretLength)
	}
	if c.Secret != nil && len(*c.Secret) < MinUISessionSecretLength {
		return fmt.Errorf("secret must be at least %d characters; generate one with: head -c 32 /dev/urandom | base64", MinUISessionSecretLength)
	}
	return nil
}
