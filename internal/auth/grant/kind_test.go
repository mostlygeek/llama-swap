package grant

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrant_Parse(t *testing.T) {
	str := func(s string) *string { return &s }

	for _, name := range []string{"root", "inference", "upstream", "operator"} {
		g, err := Parse(name, nil)
		require.NoError(t, err, name)
		assert.Equal(t, name, g.Name())
		b := &Bag{}
		b.Set(g)
		assert.True(t, b.Has(g), name)
	}

	g, err := Parse("model", str("qwen*"))
	require.NoError(t, err)
	b := &Bag{}
	b.Set(g)
	assert.True(t, b.Has(Model("qwen-7b")))
	assert.False(t, b.Has(Model("llama")))
	assert.False(t, b.Has(Operator))

	errs := []struct {
		name  string
		value *string
		want  string
	}{
		{"modle", str("x"), "unknown grant, valid grants are: allowHeaderFlag, inference, model, operator, root, upstream"},
		{"root", str("yes"), `grant "root" takes no value`},
		{"model", nil, `grant "model" needs a value`},
		{"model", str(" "), "model pattern cannot be empty"},
	}
	for _, c := range errs {
		_, err := Parse(c.name, c.value)
		assert.ErrorContains(t, err, c.want, c.name)
	}

	_, err = Parse("sk-secret-value", nil)
	assert.NotContains(t, err.Error(), "sk-secret-value")
}

func TestGrant_AccessFlagsAreSeparate(t *testing.T) {
	b := &Bag{}
	b.Set(Inference)
	assert.True(t, b.Has(Inference))
	assert.False(t, b.Has(Upstream))
	assert.False(t, b.Has(Operator))
	assert.False(t, b.Has(Model("m")))

	b = &Bag{}
	b.Set(Root)
	assert.True(t, b.Has(Operator))
	assert.True(t, b.Has(Upstream))
}
