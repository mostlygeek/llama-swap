package modelmanager

import (
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

var editAlias = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./:-]{0,127}$`)
var editFlags = map[string][]string{
	"context":   {"-c", "--ctx-size"},
	"cacheK":    {"-ctk", "--cache-type-k"},
	"cacheV":    {"-ctv", "--cache-type-v"},
	"layers":    {"-ngl", "--gpu-layers", "--n-gpu-layers"},
	"reasoning": {"--reasoning"},
	"projector": {"--mmproj", "-mm"},
}

// Only copy literal template references from the main file. Expanded commands
// can contain environment secrets and must never be serialized back to disk.
func editTemplates(root *yaml.Node, mm config.ModelManagerConfig) map[string]string {
	out := map[string]string{}
	templates := child(child(root, "modelManager"), "templates")
	for name := range mm.Templates {
		if cmd := child(child(templates, name), "cmd"); cmd != nil && cmd.Kind == yaml.ScalarNode && strings.TrimSpace(cmd.Value) != "" {
			out[name] = strings.Join(strings.Fields(cmd.Value), " ")
		}
	}
	return out
}

func newEditForm(id string, raw []byte, n *yaml.Node, cfg config.Config, groups map[string]groupSpec, templates map[string]string, listProjectors bool) editForm {
	v := map[string]string{"ttl": "-1", "name": "", "description": "", "unlisted": "false", "concurrencyLimit": "0", "evictCost": "0"}
	choices := map[string][]string{"unlisted": {"false", "true"}}
	f := editForm{id, sha(raw), v, choices, nil}
	for k := range v {
		if a := child(n, k); a != nil {
			if a.Kind != yaml.ScalarNode || strings.Contains(a.Value, "${") {
				delete(v, k)
			} else {
				v[k] = a.Value
			}
		}
	}
	v["evictCost"] = strconv.FormatInt(cfg.Models[id].EvictCost, 10)
	var aliases []string
	if a := child(n, "aliases"); a == nil || a.Decode(&aliases) == nil {
		if !slices.ContainsFunc(aliases, func(s string) bool { return !editAlias.MatchString(s) }) {
			v["aliases"] = strings.Join(aliases, ", ")
		}
	}
	var reasoningOff []string
	for alias, params := range cfg.Models[id].Filters.SetParamsByID {
		if kwargs, ok := params["chat_template_kwargs"].(map[string]any); ok && kwargs["enable_thinking"] == false {
			reasoningOff = append(reasoningOff, alias)
		}
	}
	slices.Sort(reasoningOff)
	v["reasoningOffAliases"] = strings.Join(reasoningOff, ", ")
	if len(groups) > 0 {
		choices["group"] = append([]string{""}, slices.Sorted(maps.Keys(groups))...)
		v["group"] = ""
		for name, g := range groups {
			if slices.Contains(g.Members, id) {
				v["group"] = name
			}
		}
	}
	var env []string
	if a := child(n, "env"); a == nil || a.Decode(&env) == nil {
		v["threads"] = ""
		for _, s := range env {
			if value, ok := strings.CutPrefix(s, "OMP_NUM_THREADS="); ok {
				if !inRange(value, 1, 4096) || v["threads"] != "" {
					delete(v, "threads")
					break
				}
				v["threads"] = value
			}
		}
	}
	addPlacementFields(&f, id, n, cfg)
	model, _, _, _ := launchArgs(cfg.Models[id].Cmd)
	c := child(n, "cmd")
	if model == "" || c == nil || c.Kind != yaml.ScalarNode || strings.ContainsAny(c.Value, "'\"\\#") {
		return f
	}
	cmd := strings.TrimSpace(c.Value)
	mm := cfg.ModelManager
	for _, name := range slices.Sorted(maps.Keys(templates)) {
		prefix := templates[name]
		if strings.HasPrefix(cmd, prefix+" --model ") {
			v["template"] = name
			choices["template"] = slices.Sorted(maps.Keys(templates))
			break
		}
	}
	args, _ := config.SanitizeCommand(cfg.Models[id].Cmd)
	tokens := strings.Fields(cmd)
	for k, names := range editFlags {
		value, ok := editValue(args, names)
		literal, plain := editValue(tokens, names)
		if ok && plain && value == literal {
			v[k] = value
		}
	}
	for _, k := range []string{"cacheK", "cacheV"} {
		choices[k] = []string{"f16", "q8_0", "q4_0"}
	}
	choices["reasoning"] = []string{"on", "off", "auto"}
	choices["projector"] = []string{""}
	if _, ok := v["projector"]; ok && listProjectors {
		for _, file := range scanLocal(cfg) {
			if file.MMProj && file.Missing == 0 && argValueRe.MatchString(file.Path) {
				for _, d := range mm.Dirs {
					if d.ID == file.Dir && withinResolved(d.Path, file.Path) == nil {
						choices["projector"] = append(choices["projector"], file.Path)
					}
				}
			}
		}
		if !slices.Contains(choices["projector"], v["projector"]) {
			delete(v, "projector")
		}
	}
	return f
}

func editValue(args, names []string) (string, bool) {
	val := ""
	for i, s := range args {
		key, _, equals := strings.Cut(s, "=")
		if !slices.Contains(names, key) {
			continue
		}
		if equals || val != "" || i+1 >= len(args) || !argValueRe.MatchString(args[i+1]) || strings.HasPrefix(args[i+1], "-") {
			return "", false
		}
		val = args[i+1]
	}
	return val, true
}

func inRange(value string, min, max int) bool {
	n, err := strconv.Atoi(value)
	return err == nil && n >= min && n <= max && strconv.Itoa(n) == value
}

func inlineJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func (f editForm) patch(raw []byte, n *yaml.Node, cfg config.Config, groups map[string]groupSpec, templates, changes map[string]string) ([]byte, error) {
	fields := map[string]string{}
	req := routingRequest{fields: map[string]map[string]string{f.ID: fields}}
	placementChanges := map[string]string{}
	rewriteAliasFilters := false
	cmd := ""
	if c := child(n, "cmd"); c != nil {
		cmd = strings.TrimSpace(c.Value)
	}
	original := cmd
	tpl := f.Values["template"]
	if name, ok := changes["template"]; ok {
		if !slices.Contains(f.Choices["template"], name) {
			return nil, errUnsafeEdit
		}
		cmd = templates[name] + strings.TrimPrefix(cmd, templates[tpl])
		tpl = name
	}
	for _, k := range slices.Sorted(maps.Keys(changes)) {
		value := changes[k]
		old, ok := f.Values[k]
		if !ok || old == value || len(value) > 1024 || strings.ContainsAny(value, "$\r\n\x00") {
			return nil, errUnsafeEdit
		}
		if options, ok := f.Choices[k]; ok && !slices.Contains(options, value) {
			return nil, errUnsafeEdit
		}
		if strings.HasPrefix(k, placementPrefix) {
			if err := placementChange(cfg, k, value); err != nil {
				return nil, err
			}
			placementChanges[k] = value
			continue
		}
		switch k {
		case "name", "description":
			fields[k] = quote(value)
		case "unlisted":
			fields[k] = value
		case "concurrencyLimit":
			if !inRange(value, 0, 65535) {
				return nil, errUnsafeEdit
			}
			fields[k] = value
		case "ttl":
			if !inRange(value, -1, 31536000) {
				return nil, errors.New("use -1 for global TTL or 0 to 31536000 seconds")
			}
			req.TTLs = map[string]int{}
			req.TTLs[f.ID], _ = strconv.Atoi(value)
		case "evictCost":
			if !inRange(value, 0, 1<<31-1) {
				return nil, unsafeEdit
			}
			cost, _ := strconv.ParseInt(value, 10, 64)
			req.Models = map[string]map[string]int64{f.ID: {"evictCost": cost}}
		case "aliases":
			list := []string{}
			if value != "" {
				for _, a := range strings.Split(value, ",") {
					a = strings.TrimSpace(a)
					owner, found := cfg.RealModelName(a)
					if !editAlias.MatchString(a) || a == f.ID || slices.Contains(list, a) || (found && owner != f.ID) {
						return nil, errors.New("invalid or duplicate alias")
					}
					list = append(list, a)
				}
			}
			fields[k] = inlineJSON(list)
			rewriteAliasFilters = true
		case "reasoningOffAliases":
			aliases := strings.Split(f.Values["aliases"], ",")
			if changed, ok := changes["aliases"]; ok {
				aliases = strings.Split(changed, ",")
			}
			seen := map[string]bool{}
			if value != "" {
				for _, alias := range strings.Split(value, ",") {
					alias = strings.TrimSpace(alias)
					if !editAlias.MatchString(alias) || !slices.ContainsFunc(aliases, func(existing string) bool { return strings.TrimSpace(existing) == alias }) || seen[alias] {
						return nil, errors.New("reasoning-off names must be distinct aliases of this model")
					}
					seen[alias] = true
				}
			}
			rewriteAliasFilters = true
		case "threads":
			var env []string
			if a := child(n, "env"); a != nil && a.Decode(&env) != nil {
				return nil, errUnsafeEdit
			}
			env = slices.DeleteFunc(env, func(s string) bool { return strings.HasPrefix(s, "OMP_NUM_THREADS=") })
			if value != "" {
				if !inRange(value, 1, 4096) {
					return nil, errUnsafeEdit
				}
				env = append(env, "OMP_NUM_THREADS="+value)
			}
			fields["env"] = inlineJSON(env)
		case "group":
			for name, g := range groups {
				g.Members = slices.DeleteFunc(g.Members, func(id string) bool { return id == f.ID })
				if name == value {
					g.Members = append(g.Members, f.ID)
				}
				groups[name] = g
			}
			if groupsError(groups, cfg) != nil {
				return nil, errUnsafeEdit
			}
			req.Groups = groups
		case "template":
		default:
			names := editFlags[k]
			if len(names) == 0 {
				return nil, errUnsafeEdit
			}
			if k == "layers" && !inRange(value, 0, 9999) {
				return nil, errors.New("GPU layers must be between 0 and 9999")
			}
			if k == "context" {
				if !inRange(value, 512, 16777216) {
					return nil, errors.New("context must be between 512 and 16777216 tokens")
				}
				if a := child(n, "capabilities"); child(a, "context") != nil {
					var caps map[string]any
					if a.Decode(&caps) != nil || caps == nil {
						return nil, errUnsafeEdit
					}
					caps["context"], _ = strconv.Atoi(value)
					fields["capabilities"] = inlineJSON(caps)
				}
			}
			tokens := strings.Fields(cmd)
			if old == "" {
				tokens = append(tokens, names[0], value)
			} else {
				i := slices.IndexFunc(tokens, func(s string) bool { return slices.Contains(names, s) })
				if i < 0 || i+1 >= len(tokens) || tokens[i+1] != old {
					return nil, errUnsafeEdit
				}
				if value == "" {
					tokens = slices.Delete(tokens, i, i+2)
				} else {
					tokens[i+1] = value
				}
			}
			cmd = strings.Join(tokens, " ")
		}
	}
	if rewriteAliasFilters {
		aliasValue := f.Values["aliases"]
		if changed, ok := changes["aliases"]; ok {
			aliasValue = changed
		}
		reasoningValue := f.Values["reasoningOffAliases"]
		if changed, ok := changes["reasoningOffAliases"]; ok {
			reasoningValue = changed
		}
		aliases := map[string]bool{}
		for _, alias := range strings.Split(aliasValue, ",") {
			if alias = strings.TrimSpace(alias); alias != "" {
				aliases[alias] = true
			}
		}
		newOff := map[string]bool{}
		for _, alias := range strings.Split(reasoningValue, ",") {
			if alias = strings.TrimSpace(alias); alias != "" {
				if !aliases[alias] || newOff[alias] {
					return nil, errors.New("reasoning-off names must be distinct aliases of this model")
				}
				newOff[alias] = true
			}
		}
		set := maps.Clone(cfg.Models[f.ID].Filters.SetParamsByID)
		if set == nil {
			set = map[string]map[string]any{}
		}
		for _, alias := range strings.Split(f.Values["reasoningOffAliases"], ",") {
			alias = strings.TrimSpace(alias)
			if alias == "" || newOff[alias] {
				continue
			}
			params := mapsCloneAny(set[alias])
			kwargs, ok := params["chat_template_kwargs"].(map[string]any)
			if ok && kwargs["enable_thinking"] == false {
				delete(kwargs, "enable_thinking")
				if len(kwargs) == 0 {
					delete(params, "chat_template_kwargs")
				}
				if len(params) == 0 {
					delete(set, alias)
				} else {
					set[alias] = params
				}
			}
		}
		for alias := range newOff {
			params := mapsCloneAny(set[alias])
			kwargs, ok := params["chat_template_kwargs"].(map[string]any)
			if params["chat_template_kwargs"] != nil && !ok {
				return nil, errors.New("unsupported chat_template_kwargs in alias settings")
			}
			kwargs = mapsCloneAny(kwargs)
			kwargs["enable_thinking"] = false
			params["chat_template_kwargs"] = kwargs
			set[alias] = params
		}
		filters := cfg.Models[f.ID].Filters
		filters.SetParamsByID = set
		filterValue := map[string]any{}
		if filters.StripParams != "" {
			filterValue["stripParams"] = filters.StripParams
		}
		if len(filters.SetParams) > 0 {
			filterValue["setParams"] = filters.SetParams
		}
		if len(set) > 0 {
			filterValue["setParamsByID"] = set
		}
		fields["filters"] = inlineJSON(filterValue)
	}
	if cmd != original {
		if tpl != "" {
			t := cfg.ModelManager.Templates[tpl]
			for _, k := range []string{"context", "cacheK", "cacheV"} {
				value, changed := changes[k]
				if !changed {
					if _, switched := changes["template"]; !switched {
						continue
					}
					value = f.Values[k]
				}
				if value == "" {
					continue
				}
				if k == "context" && !inRange(value, 512, t.MaxCtx) || k != "context" && !slices.Contains(t.KVTypes, value) {
					return nil, errors.New("context or cache type outside template limits")
				}
			}
		}
		fields["cmd"] = quote(cmd)
	}
	if len(placementChanges) > 0 {
		edited, err := editPlacement(raw, f.ID, cfg, placementChanges)
		if err != nil {
			return nil, err
		}
		raw = edited
	}
	next, err := setRouting(raw, req)
	if err != nil || req.Groups != nil && !groupsMatch(req.Groups, fileGroupSpecs(next)) {
		return nil, errUnsafeEdit
	}
	return next, nil
}

func validLaunchEdit(old, new config.ModelConfig, changes map[string]string) bool {
	_, launch := changes["template"]
	for k := range changes {
		if _, ok := editFlags[k]; ok {
			launch = true
		}
	}
	if !launch {
		return old.Cmd == new.Cmd
	}
	if old.Cmd == new.Cmd {
		return false
	}
	before, _, _, _ := launchArgs(old.Cmd)
	after, _, _, _ := launchArgs(new.Cmd)
	if before == "" || before != after {
		return false
	}
	args, err := config.SanitizeCommand(new.Cmd)
	if err != nil {
		return false
	}
	for k, names := range editFlags {
		if want, changed := changes[k]; changed {
			if got, ok := editValue(args, names); !ok || got != want {
				return false
			}
		}
	}
	return true
}
