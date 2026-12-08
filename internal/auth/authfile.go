package auth

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

// The authFile format:
//
//	roles:
//	  - name: coder
//	    grants:
//	      - inference
//	      - model: "qwen**"
//	keys:
//	  - name: assistant
//	    key: sk-...
//	    roles: [coder]
//	    grants:
//	      - model: "openrouter/deepseek-*"
//
// A key's grants are its own plus those of every role it lists. Grants only
// add, so a key can't have less than its roles.

type authFileDoc struct {
	Roles []authFileRole `yaml:"roles"`
	Keys  []authFileKey  `yaml:"keys"`
}

type authFileRole struct {
	Name   string    `yaml:"name"`
	Grants grantList `yaml:"grants"`
}

type authFileKey struct {
	Name   string    `yaml:"name"`
	Key    string    `yaml:"key"`
	Roles  []string  `yaml:"roles"`
	Grants grantList `yaml:"grants"`
}

// authFileEntry is one key of a parsed file with its roles' grants merged in.
type authFileEntry struct {
	name   string
	key    []byte
	grants []grant.Grant
}

// authFileName limits role and key names to what is safe in logs, metrics
// labels and UI filters.
var authFileName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// grantList decodes a list of grants: a flag by its name (`- root`), a typed
// grant as a one-entry mapping (`- model: "qwen*"`).
type grantList []grant.Grant

func (l *grantList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("line %d: grants must be a list", node.Line)
	}
	out := make(grantList, 0, len(node.Content))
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
				return fmt.Errorf("line %d: the value of grant %q must be a string", v.Line, name)
			}
		default:
			return fmt.Errorf("line %d: a grant is a name, like \"- root\", or a name and a value, like \"- model: qwen*\"", item.Line)
		}
		g, err := grant.Parse(name, value)
		if err != nil {
			return fmt.Errorf("line %d: %w", item.Line, err)
		}
		out = append(out, g)
	}
	*l = out
	return nil
}

// parseAuthFile decodes and checks a whole file. Any problem makes the whole
// file invalid, so a mistake never leaves some keys with the wrong grants.
func parseAuthFile(data []byte) ([]authFileEntry, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var doc authFileDoc
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("file is empty; use `keys: []` for a file with no keys")
		}
		return nil, redactYAMLError(err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("file must hold a single YAML document")
	}

	roles := make(map[string][]grant.Grant, len(doc.Roles))
	for i, r := range doc.Roles {
		if err := checkAuthFileName(r.Name, roles); err != nil {
			return nil, fmt.Errorf("roles[%d]: %w", i, err)
		}
		if len(r.Grants) == 0 {
			return nil, fmt.Errorf("roles[%d] (%s): grants: at least one grant is required", i, r.Name)
		}
		roles[r.Name] = r.Grants
	}

	entries := make([]authFileEntry, 0, len(doc.Keys))
	names := make(map[string]struct{}, len(doc.Keys))
	keyOwner := make(map[string]string, len(doc.Keys))
	for i, k := range doc.Keys {
		if err := checkAuthFileName(k.Name, names); err != nil {
			return nil, fmt.Errorf("keys[%d]: %w", i, err)
		}
		if err := config.ValidateAPIKey(k.Key); err != nil {
			return nil, fmt.Errorf("keys[%d] (%s): key: %w", i, k.Name, err)
		}
		if other, dup := keyOwner[k.Key]; dup {
			return nil, fmt.Errorf("keys[%d] (%s): key: same key as %q; a key can be listed only once", i, k.Name, other)
		}
		keyOwner[k.Key] = k.Name

		grants := append([]grant.Grant(nil), k.Grants...)
		for j, role := range k.Roles {
			rg, ok := roles[role]
			if !ok {
				return nil, fmt.Errorf("keys[%d] (%s): roles[%d]: unknown role %q", i, k.Name, j, role)
			}
			grants = append(grants, rg...)
		}
		if len(grants) == 0 {
			return nil, fmt.Errorf("keys[%d] (%s): no grants; list roles, grants or both", i, k.Name)
		}
		names[k.Name] = struct{}{}
		entries = append(entries, authFileEntry{name: k.Name, key: []byte(k.Key), grants: grants})
	}
	return entries, nil
}

// yamlQuotedValue matches the values yaml.v3 quotes in its type errors, e.g.
// "cannot unmarshal !!str `sk-...` into []string".
var yamlQuotedValue = regexp.MustCompile("`[^`]*`")

// redactYAMLError drops the values from a decode error, which is logged: a
// key written in the wrong place would otherwise end up in the log.
func redactYAMLError(err error) error {
	return errors.New(yamlQuotedValue.ReplaceAllString(err.Error(), "<value>"))
}

func checkAuthFileName[V any](name string, seen map[string]V) error {
	if name == "" {
		return errors.New("name is required")
	}
	if !authFileName.MatchString(name) {
		return fmt.Errorf("name %q may only use letters, digits, '.', '_' and '-'", name)
	}
	if _, dup := seen[name]; dup {
		return fmt.Errorf("name %q is used more than once", name)
	}
	return nil
}
