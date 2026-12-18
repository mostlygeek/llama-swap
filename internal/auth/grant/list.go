package grant

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// List is a list of grants as written in YAML: a flag by its name
// (`- operator`), a typed grant as a one-entry mapping (`- model: "qwen*"`).
// Decoding errors name only known kinds and line numbers, never a value.
type List []Grant

func (l *List) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		return ListError{fmt.Errorf("line %d: grants must be a list", node.Line)}
	}
	out := make(List, 0, len(node.Content))
	for _, item := range node.Content {
		var name string
		var value *string
		switch {
		case item.Kind == yaml.ScalarNode && item.Tag == "!!str":
			name = item.Value
		case item.Kind == yaml.MappingNode && len(item.Content) == 2:
			name = item.Content[0].Value
			v := item.Content[1]
			switch {
			case v.Kind == yaml.ScalarNode && v.Tag == "!!null":
			case v.Kind == yaml.ScalarNode:
				value = &v.Value
			default:
				return ListError{fmt.Errorf("line %d: a grant's value must be a string", v.Line)}
			}
		default:
			return ListError{fmt.Errorf("line %d: a grant is a name, like \"- operator\", or a name and a value, like \"- model: qwen*\"", item.Line)}
		}
		g, err := Parse(name, value)
		if err != nil {
			return ListError{fmt.Errorf("line %d: %w", item.Line, err)}
		}
		out = append(out, g)
	}
	*l = out
	return nil
}

// MarshalYAML writes the list back in the form UnmarshalYAML reads.
func (l List) MarshalYAML() (any, error) {
	out := make([]any, 0, len(l))
	for _, g := range l {
		if g.kind == nil {
			continue
		}
		if g.kind.parse == nil {
			out = append(out, g.kind.name)
		} else {
			out = append(out, map[string]any{g.kind.name: g.val})
		}
	}
	return out, nil
}

// ListError is an error from decoding a List. Its message is safe to log.
type ListError struct{ error }

func (e ListError) Unwrap() error { return e.error }
