package grant

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGrant_AnyEntryMatches(t *testing.T) {
	b := &Bag{}
	b.Set(Model("a"))
	b.Set(Model("b"))
	assert.True(t, b.Has(Model("a")))
	assert.True(t, b.Has(Model("b")))
	assert.False(t, b.Has(Model("c")))
}

func TestGrant_Root(t *testing.T) {
	b := &Bag{}
	b.Set(Root)
	assert.True(t, b.Has(Root))
	assert.True(t, b.Has(Model("any/model")))
}

func TestGrant_DefaultDeny(t *testing.T) {
	var nilBag *Bag
	assert.False(t, nilBag.Has(Root), "nil bag")

	b := &Bag{}
	assert.False(t, b.Has(Root), "empty bag")
	assert.False(t, b.Has(Model("m")), "empty bag")
	assert.False(t, b.Has(Grant{}), "zero grant")

	b.Set(Model("m"))
	assert.True(t, b.Has(Model("m")))
	assert.False(t, b.Has(Root), "Model does not imply Root")
}

func TestGrant_SealedBagPanicsOnSet(t *testing.T) {
	b := &Bag{}
	b.Set(Model("m"))
	b.Seal()
	assert.Panics(t, func() { b.Set(Root) })
	assert.True(t, b.Has(Model("m")), "sealed bag still answers")
}

func TestGrant_Merge(t *testing.T) {
	from := &Bag{}
	from.Set(Model("qwen*"))
	from.Set(Inference)

	b := &Bag{}
	b.Set(Model("llama"))
	b.Merge(from)
	assert.True(t, b.Has(Model("qwen-7b")))
	assert.True(t, b.Has(Model("llama")))
	assert.True(t, b.Has(Inference))
	assert.False(t, from.Has(Model("llama")), "merging doesn't change the source")

	b.Seal()
	assert.Panics(t, func() { b.Merge(from) })
}

func TestGrant_DuplicateKindPanics(t *testing.T) {
	assert.Panics(t, func() { flag("root") })
}

func TestGrant_String(t *testing.T) {
	b := &Bag{}
	assert.Equal(t, "none", b.String())
	b.Set(Model("secret-ish/model"))
	b.Set(Root)
	assert.Equal(t, "model,root", b.String())
}
