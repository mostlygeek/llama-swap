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

func TestGrant_FullAccess(t *testing.T) {
	b := &Bag{}
	for _, g := range FullAccess {
		b.Set(g)
	}
	assert.True(t, b.Has(Inference))
	assert.True(t, b.Has(Operator))
	assert.True(t, b.Has(Upstream))
	assert.True(t, b.Has(Model("any/model")))
	assert.True(t, b.Has(AllowHeaderFlag("no-capture")))
	assert.False(t, b.Has(SkipCapture), "a fixed list, not a wildcard")
}

func TestGrant_DefaultDeny(t *testing.T) {
	var nilBag *Bag
	assert.False(t, nilBag.Has(Operator), "nil bag")

	b := &Bag{}
	assert.False(t, b.Has(Operator), "empty bag")
	assert.False(t, b.Has(Model("m")), "empty bag")
	assert.False(t, b.Has(Grant{}), "zero grant")

	b.Set(Model("m"))
	assert.True(t, b.Has(Model("m")))
	assert.False(t, b.Has(Inference), "Model does not imply Inference")
}

func TestGrant_SealedBagPanicsOnSet(t *testing.T) {
	b := &Bag{}
	b.Set(Model("m"))
	b.Seal()
	assert.Panics(t, func() { b.Set(Operator) })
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
	assert.Panics(t, func() { flag("operator") })
}

func TestGrant_String(t *testing.T) {
	b := &Bag{}
	assert.Equal(t, "none", b.String())
	b.Set(Model("secret-ish/model"))
	b.Set(Operator)
	assert.Equal(t, "model,operator", b.String())
}
