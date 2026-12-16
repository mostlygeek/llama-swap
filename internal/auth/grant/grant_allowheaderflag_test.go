package grant

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGrant_AllowHeaderFlag(t *testing.T) {
	for _, c := range []struct {
		have, want string
		ok         bool
	}{
		{"no-capture", "no-capture", true},
		{"no-capture", "no-capture-x", false},
		{"no-*", "no-capture", true},
		{"*", "no-capture", true},
		{"no-capture", "priority", false},
	} {
		b := &Bag{}
		b.Set(AllowHeaderFlag(c.have))
		assert.Equal(t, c.ok, b.Has(AllowHeaderFlag(c.want)), "%s vs %s", c.have, c.want)
	}

	str := func(s string) *string { return &s }
	for _, bad := range []string{"", "No-Capture", "x-llama-swap-no capture", "[a]"} {
		_, err := Parse("allowHeaderFlag", str(bad))
		assert.Error(t, err, bad)
	}
}
