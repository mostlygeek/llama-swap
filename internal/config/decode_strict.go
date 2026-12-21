package config

import (
	"bytes"

	"gopkg.in/yaml.v3"
)

// decodeStrict decodes node into out and fails on keys out does not have.
// yaml.Node.Decode has no strict mode, so the node is encoded back to text
// and read with a strict decoder. (Upstream keeps it in perf.go; the fork's
// perf.go carries different content, so it lives here.)
func decodeStrict(node *yaml.Node, out any) error {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(node); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	dec := yaml.NewDecoder(&buf)
	dec.KnownFields(true)
	return dec.Decode(out)
}
