// Package grant declares what a request the auth chain allowed may do. The
// hook that allows a request sets its grants on a Bag; handlers ask with
// auth.Has. Grants are default deny: a request without a matching grant may
// not do the thing, and a grant can't be removed once set.
package grant

import (
	"sort"
	"strings"
)

// Bag holds one request's grants. The zero value is an empty bag. Only the
// auth hook that allows the request writes to it; it is sealed before
// handlers see it.
type Bag struct {
	entries map[*kind][]any
	sealed  bool
}

// Set adds g. Grants only add: a second grant of the same kind widens what
// the request may do, and nothing removes one. Values must not be changed
// after they are set. Set panics on a sealed bag: a grant added after auth is
// a bug.
func (b *Bag) Set(g Grant) {
	if b.sealed {
		panic("grant: Set on a sealed bag")
	}
	if g.kind == nil {
		return
	}
	if b.entries == nil {
		b.entries = map[*kind][]any{}
	}
	v := g.val
	if g.kind.compile != nil {
		v = g.kind.compile(v)
	}
	b.entries[g.kind] = append(b.entries[g.kind], v)
}

// Merge sets every grant of o on b. The values are shared rather than
// compiled again, so a hook can build a bag once and merge it into each
// request it allows; o must not change afterwards.
func (b *Bag) Merge(o *Bag) {
	if b.sealed {
		panic("grant: Merge on a sealed bag")
	}
	if o == nil || len(o.entries) == 0 {
		return
	}
	if b.entries == nil {
		b.entries = make(map[*kind][]any, len(o.entries))
	}
	for k, vs := range o.entries {
		b.entries[k] = append(b.entries[k], vs...)
	}
}

// Has reports whether the bag covers q. Root covers everything.
func (b *Bag) Has(q Grant) bool {
	if b == nil || q.kind == nil {
		return false
	}
	if _, ok := b.entries[Root.kind]; ok {
		return true
	}
	stored, ok := b.entries[q.kind]
	if !ok {
		return false
	}
	if q.kind.match == nil {
		return true
	}
	for _, have := range stored {
		if q.kind.match(have, q.val) {
			return true
		}
	}
	return false
}

// Seal makes later calls to Set panic.
func (b *Bag) Seal() { b.sealed = true }

// String lists the kinds set, for logs. Values are left out.
func (b *Bag) String() string {
	if b == nil || len(b.entries) == 0 {
		return "none"
	}
	names := make([]string, 0, len(b.entries))
	for k := range b.entries {
		names = append(names, k.name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}
