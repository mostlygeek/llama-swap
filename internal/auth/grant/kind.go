package grant

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Grant is one permission: a kind, and for typed kinds a value. Use one both
// to set a permission on a Bag and to ask Has about it.
type Grant struct {
	kind *kind
	val  any
}

type kind struct {
	name string
	// compile turns a value into the form match compares, once, when the
	// grant is set. nil stores the value as it is.
	compile func(have any) any
	// match reports whether a stored grant covers the one asked about. nil
	// for flags, which match when present.
	match func(have, want any) bool
	// parse turns the value written in a config file into a Grant. nil for
	// flags, which take no value.
	parse func(value string) (Grant, error)
}

// Name is the grant's kind as written in config, e.g. "model".
func (g Grant) Name() string {
	if g.kind == nil {
		return ""
	}
	return g.kind.name
}

// Parse builds the grant a config file names. A flag kind is named alone
// (value nil); a typed kind needs a value. Errors name only known kinds, never
// what was written: a key pasted into the wrong place must not reach a log.
func Parse(name string, value *string) (Grant, error) {
	k, ok := kinds[name]
	if !ok && name == "root" {
		return Grant{}, errors.New(`grant "root" was removed, use inference, operator, upstream, model: "**" and allowHeaderFlag: "*" instead`)
	}
	if !ok {
		return Grant{}, fmt.Errorf("unknown grant, valid grants are: %s", kindNames())
	}
	if k.parse == nil {
		if value != nil {
			return Grant{}, fmt.Errorf("grant %q takes no value", name)
		}
		return Grant{kind: k}, nil
	}
	if value == nil {
		return Grant{}, fmt.Errorf("grant %q needs a value", name)
	}
	g, err := k.parse(*value)
	if err != nil {
		return Grant{}, fmt.Errorf("grant %q: %w", name, err)
	}
	return g, nil
}

func kindNames() string {
	names := make([]string, 0, len(kinds))
	for name := range kinds {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// Kind builds grants of one typed kind, e.g. Model("mysource/*").
type Kind[T any] func(T) Grant

var kinds = map[string]*kind{}

// register declares a kind. Only the grant_<kind>.go files call it, through
// flag and newKind, so a duplicate name is a bug in one of them. Kind names
// will be config vocabulary, so renaming one is a breaking change.
func register(k *kind) *kind {
	if _, ok := kinds[k.name]; ok {
		panic("grant: duplicate kind " + k.name)
	}
	kinds[k.name] = k
	return k
}

// flag declares a yes/no grant.
func flag(name string) Grant {
	return Grant{kind: register(&kind{name: name})}
}

// newKind declares a typed grant. parse reads a T from config and rejects
// values that can never match; compile prepares a stored value C from a T
// once, in Set; match reports whether a stored C covers the asked-about T.
func newKind[T, C any](name string, parse func(string) (T, error), compile func(T) C, match func(have C, want T) bool) Kind[T] {
	k := &kind{
		name:    name,
		compile: func(v any) any { return compile(v.(T)) },
		match:   func(have, want any) bool { return match(have.(C), want.(T)) },
	}
	k.parse = func(s string) (Grant, error) {
		v, err := parse(s)
		if err != nil {
			return Grant{}, err
		}
		return Grant{kind: k, val: v}, nil
	}
	register(k)
	return func(v T) Grant { return Grant{kind: k, val: v} }
}
