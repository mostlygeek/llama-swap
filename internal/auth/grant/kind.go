package grant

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

// newKind declares a typed grant. compile prepares a stored value C from a T
// once, in Set; match reports whether a stored C covers the asked-about T.
func newKind[T, C any](name string, compile func(T) C, match func(have C, want T) bool) Kind[T] {
	k := register(&kind{
		name:    name,
		compile: func(v any) any { return compile(v.(T)) },
		match:   func(have, want any) bool { return match(have.(C), want.(T)) },
	})
	return func(v T) Grant { return Grant{kind: k, val: v} }
}
