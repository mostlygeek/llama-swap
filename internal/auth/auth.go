// Package auth builds the chain of auth hooks that decides whether a request
// may use llama-swap. The hooks run in order; the first one to allow the
// request ends the chain, and a request none allows is refused.
package auth

import (
	"fmt"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// Decision is a hook's verdict on a request. Only Allow ends the chain; Deny
// and Pass both move on to the next hook and differ only in what the debug
// log says.
type Decision int

const (
	// Deny means the request presented a credential this hook doesn't
	// accept. It is the zero value.
	Deny Decision = iota
	// Allow grants access and ends the chain.
	Allow
	// Pass means the hook has no opinion, e.g. the request carries no key.
	Pass
)

func (d Decision) String() string {
	switch d {
	case Deny:
		return "deny"
	case Allow:
		return "allow"
	case Pass:
		return "pass"
	default:
		return fmt.Sprintf("Decision(%d)", int(d))
	}
}

// Hook is one built entry of the auth chain. Hooks are shared by every
// request and must be safe for concurrent use; per-request state belongs on
// the Identity, which is fresh for each hook.
type Hook interface {
	// Name identifies the hook in logs, e.g. "auth[0]:apiKeys".
	Name() string
	// Auth decides the request and may record what it learned on id,
	// including the request's grants on Allow. An error means the hook
	// could not decide, not that access is denied.
	Auth(r *http.Request, id *Identity) (Decision, error)
}

// Logger is where hooks report what happens outside a single request, such
// as a file they read changing. NewHooks prefixes each message with the
// hook's name.
type Logger interface {
	Debugf(format string, args ...any)
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
}

// authorizer is what a hook implementation provides; NewHooks adds the name.
type authorizer interface {
	Auth(r *http.Request, id *Identity) (Decision, error)
}

// constructors maps each config.AuthHookName to the function that builds it.
// Each constructor asserts its own settings type: config decodes settings
// into the type it registers for the same name, so a mismatch is a bug in
// these two tables, which TestAuth_ConstructorsMatchConfig guards.
var constructors = map[config.AuthHookName]func(config.AuthHookSettings, Logger) (authorizer, error){
	config.AuthHookAllow:     newHookAllow,
	config.AuthHookAnonymous: newHookAnonymous,
	config.AuthHookAPIKeys:   newHookAPIKeys,
	config.AuthHookAuthFile:  newHookAuthFile,
}

// NewHooks builds the chain from a validated config, typically
// config.Config.EffectiveAuth(). Its errors are the ones config validation
// can't catch, such as a file a hook reads being unreadable. log may be nil.
func NewHooks(hooks []config.AuthHook, log Logger) ([]Hook, error) {
	out := make([]Hook, 0, len(hooks))
	for i, h := range hooks {
		build, ok := constructors[h.Use]
		if !ok {
			return nil, fmt.Errorf("auth[%d]: unknown hook %q", i, h.Use)
		}
		name := fmt.Sprintf("auth[%d]:%s", i, h.Use)
		a, err := build(h.Settings, prefixLogger{log: log, prefix: "auth." + name + ": "})
		if err != nil {
			return nil, fmt.Errorf("auth[%d] (%s): %w", i, h.Use, err)
		}
		out = append(out, namedHook{authorizer: a, name: name})
	}
	return out, nil
}

type prefixLogger struct {
	log    Logger
	prefix string
}

func (l prefixLogger) Debugf(format string, args ...any) {
	if l.log != nil {
		l.log.Debugf(l.prefix+format, args...)
	}
}

func (l prefixLogger) Infof(format string, args ...any) {
	if l.log != nil {
		l.log.Infof(l.prefix+format, args...)
	}
}

func (l prefixLogger) Warnf(format string, args ...any) {
	if l.log != nil {
		l.log.Warnf(l.prefix+format, args...)
	}
}

type namedHook struct {
	authorizer
	name string
}

func (h namedHook) Name() string { return h.name }
