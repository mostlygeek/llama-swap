package config

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var serverPrefixName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// These first path segments belong to existing API, UI and management routes.
var reservedServerPrefixes = strings.Fields("api v v1 ui upstream comfyui audiocpp audioapi sdapi models logs health wol-health metrics running unload favicon.ico props completion completions embeddings embedding rerank reranking infill slots")

type ServerPassthrough struct {
	DefaultModel string
	Models       map[string]bool
}

// ServerPassthroughs groups managed models by their declared server prefix.
// Call ValidateServerPassthroughs before constructing routes from this result.
func (c Config) ServerPassthroughs() map[string]ServerPassthrough {
	groups := make(map[string]ServerPassthrough)
	for id, model := range c.Models {
		if model.ServerPassthroughPrefix == "" {
			continue
		}
		prefix, option, _ := strings.Cut(model.ServerPassthroughPrefix, ":")
		group := groups[prefix]
		if group.Models == nil {
			group.Models = make(map[string]bool)
		}
		group.Models[id] = true
		if option == "default" {
			group.DefaultModel = id
		}
		groups[prefix] = group
	}
	return groups
}

func (c Config) ValidateServerPassthroughs() error {
	defaults := make(map[string]string)
	ids := make([]string, 0, len(c.Models))
	for id := range c.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		value := c.Models[id].ServerPassthroughPrefix
		if value == "" {
			continue
		}
		prefix, option, hasOption := strings.Cut(value, ":")
		if !serverPrefixName.MatchString(prefix) || hasOption && option != "default" {
			return fmt.Errorf("model %s: serverPassthroughPrefix must be a lowercase path segment, optionally followed by :default", id)
		}
		for _, reserved := range reservedServerPrefixes {
			if prefix == reserved {
				return fmt.Errorf("model %s: serverPassthroughPrefix %q conflicts with an existing route", id, prefix)
			}
		}
		if hasOption {
			if previous, ok := defaults[prefix]; ok {
				return fmt.Errorf("serverPassthroughPrefix %q has multiple default models: %s and %s", prefix, previous, id)
			}
			defaults[prefix] = id
		}
	}
	return nil
}
