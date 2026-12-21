package grant

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGrant_ModelPatterns(t *testing.T) {
	cases := []struct {
		pattern, model string
		want           bool
	}{
		{"mysource/qwen*", "mysource/qwen-32b", true},
		{"mysource/qwen*", "othersource/modelid", false},
		{"mysource/qwen*", "mysource/model", false},
		{"mysource/qwen*", "mysource/qwen/32b", false},
		{"mysource/*", "mysource/a", true},
		{"mysource/*", "mysource/a/b", false},
		{"mysource/**", "mysource/a/b", true},
		{"*", "local-model", true},
		{"*", "mysource/a", false},
		{"**", "mysource/a/b", true},
		{"**/qwen*", "a/b/qwen-7b", true},
		{"**/qwen*", "qwen-7b", false},
		{"qwen.7b", "qwenX7b", false},
		{"qwen-7b", "qwen-7b", true},
		{"qwen-7b", "qwen-7b-instruct", false},
		{"", "", false},
		{"a(b)+", "a(b)+", true},
	}
	for _, c := range cases {
		b := &Bag{}
		b.Set(Model(c.pattern))
		assert.Equal(t, c.want, b.Has(Model(c.model)), "grant %q, ask %q", c.pattern, c.model)
	}
}
