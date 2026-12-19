package modelmanager

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

type RegisterRequest struct {
	Policy   string            `json:"policy"`
	Reserve  int               `json:"reserve"`
	Name     string            `json:"name"`
	Template string            `json:"template"`
	Dir      string            `json:"dir"`
	Repo     string            `json:"repo"`
	File     string            `json:"file"`   // first shard, path inside the repo
	MMProj   string            `json:"mmproj"` // optional, path inside the repo
	Ctx      int               `json:"ctx"`
	KVType   string            `json:"kvType"`
	Extra    []string          `json:"extra"`
	GPU      string            `json:"gpu,omitempty"`      // empty/single, one UUID, or "auto"
	GPUPools map[string]string `json:"gpuPools,omitempty"` // UUID -> capacity pool
	// ConfigSHA is the sha256 of the config file the preview was made from;
	// apply refuses if the file changed since.
	ConfigSHA string `json:"configSha"`
	// PlanSHA is the preview's planSha; apply refuses a different plan, as
	// when the GGUF or a template default changed since.
	PlanSHA string `json:"planSha"`
}

type RegisterPlan struct {
	Estimate   *Estimate        `json:"estimate,omitempty"`
	Name       string           `json:"name"`
	Group      string           `json:"group"`
	Cmd        string           `json:"cmd"`
	TTL        int              `json:"ttl"`
	GPUModels  []GPUModelPlan   `json:"gpuModels,omitempty"`
	GPUUUID    string           `json:"-"`
	Capacities map[string]int64 `json:"-"`
	EvictCost  int64            `json:"-"`
	Unlisted   bool             `json:"-"`
	Diff       string           `json:"diff"`
	ConfigSHA  string           `json:"configSha"`
	PlanSHA    string           `json:"planSha"` // the config the plan would write
	newRaw     []byte
}

type GPUModelPlan struct {
	ID              string `json:"id"`
	UUID            string `json:"uuid"`
	Pool            string `json:"pool"`
	CapacityMiB     int64  `json:"capacityMiB"`
	Fits            bool   `json:"fits"`
	PoolScale       int64  `json:"-"`
	SourcePool      string `json:"-"`
	SourcePoolScale int64  `json:"-"`
}

var (
	modelNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,63}$`)
	argValueRe  = regexp.MustCompile(`^[A-Za-z0-9_.,:+/=-]{1,200}$`)
	numberRe    = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
)

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// validateExtra admits only allow-listed flags and plain values; anything
// that could reach a shell, a macro (${...}) or override the template's own
// flags is refused.
func validateExtra(extra, allowed []string) error {
	if len(extra) > 24 {
		return errors.New("too many extra arguments")
	}
	for _, a := range extra {
		if !argValueRe.MatchString(a) {
			return fmt.Errorf("argument %q has characters that are not allowed", a)
		}
		if strings.HasPrefix(a, "-") && !numberRe.MatchString(a) {
			flag, _, _ := strings.Cut(a, "=")
			if !slices.Contains(allowed, flag) {
				return fmt.Errorf("flag %s is not in modelManager.allowedFlags", flag)
			}
		}
	}
	return nil
}

func (m *Manager) plan(cfg config.Config, raw []byte, req RegisterRequest) (*RegisterPlan, error) {
	originalRaw := bytes.Clone(raw)
	mm := cfg.ModelManager
	tpl, ok := mm.Templates[req.Template]
	if !ok {
		return nil, fmt.Errorf("unknown template %q", req.Template)
	}
	if !modelNameRe.MatchString(req.Name) {
		return nil, errors.New("model name: lowercase letters, digits, '.', '_' or '-', 2-64 chars")
	}
	if _, exists := cfg.Models[req.Name]; exists {
		return nil, fmt.Errorf("model %q already exists", req.Name)
	}
	if _, exists := cfg.Selectors[req.Name]; exists {
		return nil, fmt.Errorf("name %q is already used by a selector", req.Name)
	}
	if real, found := cfg.RealModelName(req.Name); found && real != "" {
		return nil, fmt.Errorf("%q is already used by model %q", req.Name, real)
	}
	if !slices.Contains(fileGroups(raw), tpl.Group) {
		return nil, fmt.Errorf("template group %q does not exist in config", tpl.Group)
	}
	ctx := req.Ctx
	if ctx == 0 {
		ctx = tpl.DefaultCtx
	}
	if ctx < 512 || ctx > tpl.MaxCtx {
		return nil, fmt.Errorf("context must be between 512 and %d", tpl.MaxCtx)
	}
	kv := req.KVType
	if kv == "" {
		kv = tpl.KVTypes[0]
	}
	if !slices.Contains(tpl.KVTypes, kv) {
		return nil, fmt.Errorf("KV type %q not allowed by template", kv)
	}
	if err := validateExtra(req.Extra, mm.AllowedFlags); err != nil {
		return nil, err
	}
	dir, ok := findDir(mm, req.Dir)
	if !ok {
		return nil, errors.New("unknown dir")
	}
	model, err := localTargetPath(dir, req.Repo, req.File)
	if err != nil {
		return nil, err
	}
	if err := shardsPresent(model); err != nil {
		return nil, err
	}
	prefix := rawTemplateCmd(raw, req.Template, tpl.Cmd)
	if strings.HasPrefix(strings.TrimSpace(prefix[strings.LastIndex(prefix, "\n")+1:]), "#") {
		prefix += "\n"
	}
	args := []string{prefix, "--model", launchPath(model), "-c", strconv.Itoa(ctx), "-ctk", kv, "-ctv", kv}
	var projSize int64
	if req.MMProj != "" {
		proj, err := localTargetPath(dir, req.Repo, req.MMProj)
		if err != nil {
			return nil, err
		}
		fi, err := os.Stat(proj)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("mmproj not downloaded: %s", filepath.Base(proj))
		}
		projSize = fi.Size()
		args = append(args, "--mmproj", launchPath(proj))
	}
	args = append(args, req.Extra...)
	var preview *Estimate
	if req.Policy != "" && req.Policy != "manual" {
		parts, _, err := localHeaders(model)
		if err != nil {
			return nil, fmt.Errorf("cannot read GGUF for automatic placement: %w", err)
		}
		vram, ram, _, _ := m.limits(mm)
		var flags []string
		preview, flags, err = m.proposePlacement(parts, projSize, ctx, kv, vram, ram, tpl.Cmd+"\n"+strings.Join(req.Extra, " "), req.Policy, req.Reserve)
		if err != nil {
			return nil, err
		}
		args = append(args, flags...)
	}
	p := &RegisterPlan{Estimate: preview, Name: req.Name, Group: tpl.Group, Cmd: strings.Join(args, " "), TTL: tpl.TTL, ConfigSHA: sha(raw)}
	from := req.Repo
	if from == "" {
		from = "a local file"
	}
	note := func(date string) string { return fmt.Sprintf("added by the model manager %s from %s", date, from) }
	if req.GPU == "auto" || req.GPU != "" && req.GPU != "single" {
		p.GPUModels, err = m.planGPUModels(cfg, req, model, ctx, kv, projSize, p.Cmd)
		if err != nil {
			return nil, err
		}
	}
	if len(p.GPUModels) > 0 {
		scales := map[string]int64{}
		for _, gm := range p.GPUModels {
			if gm.Pool == "" {
				continue
			}
			if prior, ok := scales[gm.Pool]; ok && prior != gm.PoolScale {
				return nil, fmt.Errorf("pool %q maps to GPUs with different capacity units", gm.Pool)
			}
			scales[gm.Pool] = gm.PoolScale
			if gm.SourcePool != "" {
				scales[gm.SourcePool] = gm.SourcePoolScale
			}
		}
		raw, err = normalizeGPUCapacityPools(raw, cfg, scales)
		if err != nil {
			return nil, err
		}
	}
	if req.GPU == "auto" {
		p.newRaw = raw
		for _, gm := range p.GPUModels {
			copyPlan := *p
			copyPlan.Name = gm.ID
			copyPlan.GPUUUID = gm.UUID
			copyPlan.Capacities = map[string]int64{gm.Pool: gm.CapacityMiB}
			copyPlan.EvictCost = 0
			copyPlan.Unlisted = true
			var diff string
			p.newRaw, diff, err = insertModel(p.newRaw, &copyPlan, note(time.Now().Format("2006-01-02")))
			if err != nil {
				return nil, err
			}
			p.Diff += diff
		}
		p.newRaw, err = insertFitSelector(p.newRaw, req.Name, gpuTargetIDs(p.GPUModels))
		if err != nil {
			return nil, err
		}
		p.Diff += "\n+selectors:\n+  " + req.Name + ": {strategy: fit, targets: [" + strings.Join(gpuTargetIDs(p.GPUModels), ", ") + "]}\n"
	} else if len(p.GPUModels) == 1 {
		p.GPUUUID = p.GPUModels[0].UUID
		if p.GPUModels[0].Pool != "" {
			p.Capacities = map[string]int64{p.GPUModels[0].Pool: p.GPUModels[0].CapacityMiB}
		}
		p.newRaw, p.Diff, err = insertModel(raw, p, note(time.Now().Format("2006-01-02")))
	} else {
		p.newRaw, p.Diff, err = insertModel(raw, p, note(time.Now().Format("2006-01-02")))
	}
	if err != nil {
		return nil, err
	}
	if len(p.GPUModels) > 0 {
		p.Diff = configDiff(originalRaw, p.newRaw)
	}
	// The hash leaves out the date, so a preview stays valid past midnight.
	var stable []byte
	if req.GPU == "auto" {
		stable = raw
		for _, gm := range p.GPUModels {
			copyPlan := *p
			copyPlan.Name, copyPlan.GPUUUID = gm.ID, gm.UUID
			copyPlan.Capacities, copyPlan.EvictCost, copyPlan.Unlisted = map[string]int64{gm.Pool: gm.CapacityMiB}, 0, true
			stable, _, err = insertModel(stable, &copyPlan, note("DATE"))
			if err != nil {
				return nil, err
			}
		}
		stable, err = insertFitSelector(stable, req.Name, gpuTargetIDs(p.GPUModels))
	} else {
		stable, _, err = insertModel(raw, p, note("DATE"))
	}
	if err != nil {
		return nil, err
	}
	p.PlanSHA = sha(stable)
	return p, nil
}

func registerPlanPresent(cfg, expected config.Config, p *RegisterPlan, req RegisterRequest) bool {
	if req.GPU != "auto" {
		return reflect.DeepEqual(cfg.Models[p.Name], expected.Models[p.Name])
	}
	selector, ok := cfg.Selectors[p.Name]
	if !ok || selector.Strategy != config.SelectorStrategyFit || !slices.Equal(selector.Targets, gpuTargetIDs(p.GPUModels)) {
		return false
	}
	for _, model := range p.GPUModels {
		if !reflect.DeepEqual(cfg.Models[model.ID], expected.Models[model.ID]) {
			return false
		}
	}
	return true
}

func quote(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSpace(b.String())
}

func child(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// insertModel adds the group member and the model entry as new text lines,
// leaving every existing byte of the file in place, then proves the parsed
// result equals the old config plus exactly those two additions.
func insertModel(raw []byte, p *RegisterPlan, note string) ([]byte, string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, "", err
	}
	if len(doc.Content) != 1 {
		return nil, "", errors.New("config is not a single YAML document")
	}
	root := doc.Content[0]
	members := child(child(groupsNode(root), p.Group), "members")
	models := child(root, "models")
	if members == nil || members.ShortTag() != "!!null" && (members.Kind != yaml.SequenceNode || len(members.Content) > 0 && members.Style&yaml.FlowStyle != 0) {
		return nil, "", fmt.Errorf("groups.%s.members must be a block list or []", p.Group)
	}
	if models == nil || models.ShortTag() != "!!null" && (models.Kind != yaml.MappingNode || len(models.Content) > 0 && models.Style&yaml.FlowStyle != 0) {
		return nil, "", errors.New("models must be a block mapping or {}")
	}
	lines := strings.SplitAfter(string(raw), "\n")
	indentOf := func(line int) string { l := lines[line-1]; return l[:len(l)-len(strings.TrimLeft(l, " "))] }
	replaced := map[int]string{} // line number -> original text of an expanded line
	// Empty containers and null keys left by removing the last item expand in place.
	expand := func(node *yaml.Node, key, empty string) (int, string, error) {
		line := node.Line
		l := lines[line-1]
		field, comment, hasComment := strings.Cut(l, "#")
		name, value, ok := strings.Cut(field, ":")
		value = strings.TrimSpace(value)
		if !ok || strings.Trim(strings.TrimSpace(name), "'\"") != key || value != "" && value != empty && value != "null" && value != "~" {
			return 0, "", fmt.Errorf("unsupported empty %s layout", key)
		}
		replaced[line] = strings.TrimRight(l, "\r\n")
		lines[line-1] = name + ":\n"
		if hasComment {
			lines[line-1] = name + ": #" + strings.TrimRight(comment, "\r\n") + "\n"
		}
		if line == len(lines) {
			lines = append(lines, "")
		}
		return line + 1, indentOf(line) + "  ", nil
	}
	var mi, gi string
	var modelLine, memberLine int
	var err error
	if len(models.Content) == 0 {
		modelLine, mi, err = expand(models, "models", "{}")
		if err != nil {
			return nil, "", err
		}
	} else {
		modelLine = models.Content[0].Line
		mi = indentOf(modelLine)
		for modelLine > 1 && strings.HasPrefix(strings.TrimSpace(lines[modelLine-2]), "#") {
			modelLine--
		}
	}
	if len(members.Content) > 0 {
		memberLine = members.Content[0].Line
		gi = indentOf(memberLine)
	} else {
		memberLine, gi, err = expand(members, "members", "[]")
		if err != nil {
			return nil, "", err
		}
	}
	memberText := gi + "- " + quote(p.Name) + "\n"
	modelText := mi + "# " + note + "\n" +
		mi + quote(p.Name) + ":\n" +
		mi + "  cmd: " + quote(p.Cmd) + "\n" +
		mi + "  ttl: " + strconv.Itoa(p.TTL) + "\n"
	if p.GPUUUID != "" {
		modelText += mi + "  env: [" + quote("CUDA_VISIBLE_DEVICES="+p.GPUUUID) + "]\n"
	}
	if len(p.Capacities) > 0 {
		var vals []string
		for pool, usage := range p.Capacities {
			vals = append(vals, quote(pool)+": "+strconv.FormatInt(usage, 10))
		}
		slices.Sort(vals)
		modelText += mi + "  capacities: {" + strings.Join(vals, ", ") + "}\n"
	}
	if p.EvictCost != 0 {
		modelText += mi + "  evict_cost: " + strconv.FormatInt(p.EvictCost, 10) + "\n"
	}
	if p.Unlisted {
		modelText += mi + "  unlisted: true\n"
	}
	modelText += "\n"

	inserts := map[int]string{memberLine: memberText}
	inserts[modelLine] += modelText
	var out strings.Builder
	var diff strings.Builder
	n := 0 // line number in the new file
	for i, l := range lines {
		if text, ok := inserts[i+1]; ok {
			out.WriteString(text)
			for _, dl := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
				n++
				fmt.Fprintf(&diff, "+%5d  %s\n", n, dl)
			}
		}
		out.WriteString(l)
		n++
		if old, ok := replaced[i+1]; ok && old != strings.TrimRight(l, "\r\n") {
			fmt.Fprintf(&diff, "-%5s  %s\n+%5d  %s\n", "", old, n, strings.TrimRight(l, "\r\n"))
		}
	}
	newRaw := []byte(out.String())

	var before, after map[string]any
	if err := yaml.Unmarshal(raw, &before); err != nil {
		return nil, "", err
	}
	if err := yaml.Unmarshal(newRaw, &after); err != nil {
		return nil, "", fmt.Errorf("generated YAML does not parse: %w", err)
	}
	g, ok := groupMap(before)[p.Group].(map[string]any)
	if !ok {
		return nil, "", errors.New("invalid group")
	}
	prev, _ := g["members"].([]any)
	g["members"] = append([]any{p.Name}, prev...)
	if before["models"] == nil {
		before["models"] = map[string]any{}
	}
	wantModel := map[string]any{"cmd": p.Cmd, "ttl": p.TTL}
	if p.GPUUUID != "" {
		wantModel["env"] = []any{"CUDA_VISIBLE_DEVICES=" + p.GPUUUID}
	}
	if len(p.Capacities) > 0 {
		caps := map[string]any{}
		for pool, usage := range p.Capacities {
			caps[pool] = int(usage)
		}
		wantModel["capacities"] = caps
	}
	if p.EvictCost != 0 {
		wantModel["evict_cost"] = p.EvictCost
	}
	if p.Unlisted {
		wantModel["unlisted"] = true
	}
	before["models"].(map[string]any)[p.Name] = wantModel
	if !reflect.DeepEqual(before, after) {
		return nil, "", errors.New("generated YAML changes more than the new model: refusing")
	}
	return newRaw, diff.String(), nil
}

// shardsPresent checks the file and, for a split GGUF given by its first
// shard, every other shard next to it.
func shardsPresent(first string) error {
	paths, err := shardPaths(first)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("model file not downloaded: %s", filepath.Base(p))
		}
	}
	return nil
}

// rawTemplateCmd returns the template command as written in the config file,
// macros unexpanded, so a registered model keeps following ${server-p40} and
// friends like hand-written entries do. The loaded (expanded) value is the
// fallback when the template lives in another config source.
func rawTemplateCmd(raw []byte, name, loaded string) string {
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) == nil && len(doc.Content) == 1 {
		if n := child(child(child(doc.Content[0], "modelManager"), "templates"), name); n != nil {
			if c := child(n, "cmd"); c != nil && c.Kind == yaml.ScalarNode && strings.TrimSpace(c.Value) != "" {
				return strings.TrimSpace(c.Value)
			}
		}
	}
	return strings.TrimSpace(loaded)
}

// fileGroups lists the group names written in the config. The capacity
// router does not load groups, but they stay in the file for switching back.
func fileGroups(raw []byte) []string {
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 {
		return nil
	}
	var out []string
	if g := groupsNode(doc.Content[0]); g != nil && g.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(g.Content); i += 2 {
			out = append(out, g.Content[i].Value)
		}
	}
	slices.Sort(out)
	return out
}

// groupsNode finds the groups mapping: legacy top level or under routing.
func groupsNode(root *yaml.Node) *yaml.Node {
	if g := child(root, "groups"); g != nil {
		return g
	}
	return child(child(child(child(root, "routing"), "router"), "settings"), "groups")
}

// shardPaths lists every file of a model given its only file or, for a split
// GGUF, its first shard.
func shardPaths(first string) ([]string, error) {
	paths := []string{first}
	if m := shardRe.FindStringSubmatch(first); m != nil {
		if m[1] != "00001" {
			return nil, errors.New("give the first shard (-00001-of-N) of a split model")
		}
		n, _ := strconv.Atoi(m[2])
		if n < 1 || n > 1024 {
			return nil, errors.New("invalid shard count")
		}
		prefix := strings.TrimSuffix(first, m[0])
		for i := 2; i <= n; i++ {
			paths = append(paths, fmt.Sprintf("%s-%05d-of-%s%s", prefix, i, m[2], m[3]))
		}
	}
	return paths, nil
}

func groupMap(root map[string]any) map[string]any {
	if groups, ok := root["groups"].(map[string]any); ok {
		return groups
	}
	for _, k := range []string{"routing", "router", "settings", "groups"} {
		root, _ = root[k].(map[string]any)
	}
	return root
}
func launchPath(path string) string {
	if runtime.GOOS == "windows" {
		return "\"" + path + "\""
	}
	if strings.ContainsAny(path, " \t'\"\\") {
		return "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(path) + "\""
	}
	return path
}
