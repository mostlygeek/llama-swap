package modelmanager

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

func canonicalHFRepo(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if u, err := url.Parse(value); err == nil && u.IsAbs() {
		if !strings.EqualFold(u.Hostname(), "huggingface.co") {
			return ""
		}
		value = u.Path
	}
	parts := strings.Split(strings.Trim(value, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	for _, part := range parts[:2] {
		if part == "." || part == ".." || strings.ContainsAny(part, "?#\\") {
			return ""
		}
	}
	return parts[0] + "/" + parts[1]
}

func modelRepository(meta map[string]any) string {
	for _, key := range []string{"general.repo_url", "general.base_model.0.repo_url"} {
		if repo := canonicalHFRepo(metaStringValue(meta[key])); repo != "" {
			return repo
		}
	}
	return ""
}

func metaStringValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []string:
		if len(v) > 0 {
			return v[0]
		}
	case []any:
		if len(v) > 0 {
			if s, ok := v[0].(string); ok {
				return s
			}
		}
	}
	return ""
}

type RegisterRequest struct {
	Policy              string            `json:"policy"`
	Reserve             int               `json:"reserve"`
	Name                string            `json:"name"`
	Template            string            `json:"template"`
	Dir                 string            `json:"dir"`
	Repo                string            `json:"repo"`
	File                string            `json:"file"`   // first shard, path inside the repo
	MMProj              string            `json:"mmproj"` // optional, path inside the repo
	Ctx                 int               `json:"ctx"`
	CtxAuto             bool              `json:"ctxAuto,omitempty"`
	KVType              string            `json:"kvType"`
	Extra               []string          `json:"extra"`
	Aliases             []string          `json:"aliases,omitempty"`
	ReasoningOffAliases []string          `json:"reasoningOffAliases,omitempty"`
	GPU                 string            `json:"gpu,omitempty"`          // empty/single, one UUID, or "auto"
	GPUPools            map[string]string `json:"gpuPools,omitempty"`     // UUID -> capacity pool
	GPUPoolUnits        map[string]string `json:"gpuPoolUnits,omitempty"` // UUID -> explicit MiB or GiB when the pool total is ambiguous
	// ConfigSHA is the sha256 of the config file the preview was made from;
	// apply refuses if the file changed since.
	ConfigSHA string `json:"configSha"`
	// PlanSHA is the preview's planSha; apply refuses a different plan, as
	// when the GGUF or a template default changed since.
	PlanSHA string `json:"planSha"`
}

type registerAPIError struct {
	code string
	msg  string
}

func (e registerAPIError) Error() string     { return e.msg }
func (e registerAPIError) ErrorCode() string { return e.code }

type RegisterPlan struct {
	Estimate            *Estimate        `json:"estimate,omitempty"`
	Name                string           `json:"name"`
	Group               string           `json:"group"`
	Cmd                 string           `json:"cmd"`
	TTL                 int              `json:"ttl"`
	Aliases             []string         `json:"aliases,omitempty"`
	ReasoningOffAliases []string         `json:"reasoningOffAliases,omitempty"`
	Ctx                 int              `json:"ctx"`
	CtxPerSlot          int              `json:"ctxPerSlot"`
	Sequences           int              `json:"sequences"`
	PlacementSingleMiB  int64            `json:"placementSingleMiB,omitempty"`
	GPUModels           []GPUModelPlan   `json:"gpuModels,omitempty"`
	GPUUUID             string           `json:"-"`
	Capacities          map[string]int64 `json:"-"`
	EvictCost           int64            `json:"-"`
	Unlisted            bool             `json:"-"`
	Diff                string           `json:"diff"`
	ConfigSHA           string           `json:"configSha"`
	PlanSHA             string           `json:"planSha"` // the config the plan would write
	newRaw              []byte
}

type GPUModelPlan struct {
	ID          string `json:"id"`
	UUID        string `json:"uuid"`
	Pool        string `json:"pool"`
	CapacityMiB int64  `json:"capacityMiB"`
	Fits        bool   `json:"fits"`
	PoolScale   int64  `json:"-"`
}

// Placement keeps a fixed floor plus a small fractional reserve for allocator
// and runtime variation. This is intentionally independent of the disk margin.
const (
	placementMemoryMarginMinMiB = int64(512)
	placementMemoryMarginRate   = 0.03
)

func placementMemoryMarginMiB(estimateMiB float64) int64 {
	return max(placementMemoryMarginMinMiB, int64(math.Ceil(estimateMiB*placementMemoryMarginRate)))
}

func placementMarginMiB(cfg config.Config, selectedGPU string) int64 {
	var margin int64
	cp := cfg.Routing.Router.Settings.Capacity
	if cp != nil && cp.Placement != nil {
		for _, gpu := range cp.Placement.GPUs {
			if selectedGPU != "" && selectedGPU != "single" && normalizedGPUUUID(selectedGPU) != normalizedGPUUUID(gpu.UUID) {
				continue
			}
			margin = max(margin, gpu.MarginMiB)
		}
	}
	return margin
}

func placementReservationMiB(estimateMiB float64, configuredMarginMiB int64) int64 {
	return int64(math.Ceil(estimateMiB)) + max(0, placementMemoryMarginMiB(estimateMiB)-configuredMarginMiB)
}

type registerInspectRequest struct {
	Dir  string `json:"dir"`
	Repo string `json:"repo"`
	File string `json:"file"`
}

func (m *Manager) handleRegisterInspect(w http.ResponseWriter, r *http.Request, cfg config.Config) {
	var req registerInspectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	dir, ok := findDir(cfg.ModelManager, req.Dir)
	if !ok || dir.Kind == "assets" {
		writeErr(w, http.StatusBadRequest, errors.New("unknown model directory"))
		return
	}
	model, err := localTargetPath(dir, req.Repo, req.File)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	h, err := localHeader(model)
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("cannot inspect GGUF: %w", err))
		return
	}
	metaString := func(keys ...string) string {
		for _, key := range keys {
			switch value := h.Meta[key].(type) {
			case string:
				if strings.TrimSpace(value) != "" {
					return strings.TrimSpace(value)
				}
			case []string:
				if len(value) > 0 && strings.TrimSpace(value[0]) != "" {
					return strings.TrimSpace(value[0])
				}
			case []any:
				if len(value) > 0 {
					if text, ok := value[0].(string); ok && strings.TrimSpace(text) != "" {
						return strings.TrimSpace(text)
					}
				}
			}
		}
		return ""
	}
	chat := strings.ToLower(metaString("tokenizer.chat_template"))
	reasoning := strings.Contains(chat, "enable_thinking") || strings.Contains(chat, "<think>")
	reasoningDefault := "template default"
	if strings.Contains(chat, "enable_thinking = true") || strings.Contains(chat, "enable_thinking=true") {
		reasoningDefault = "on"
	} else if strings.Contains(chat, "enable_thinking = false") || strings.Contains(chat, "enable_thinking=false") {
		reasoningDefault = "off"
	}
	visionModel := strings.Contains(strings.ToLower(h.Arch), "vl") || strings.Contains(strings.ToLower(h.Arch), "vision")
	for key := range h.Meta {
		visionModel = visionModel || strings.HasPrefix(strings.ToLower(key), "clip.") || strings.Contains(strings.ToLower(key), ".vision.")
	}
	var projectors []string
	var projectorDefault string
	if visionModel {
		targetDim := metaInt(h.Meta, "clip.vision.projection_dim")
		targetEmbedding := metaInt(h.Meta, h.Arch+".embedding_length")
		entries, readErr := os.ReadDir(filepath.Clean(filepath.Dir(model)))
		if readErr == nil {
			root := dir.Path
			if req.Repo != "" {
				root = filepath.Join(root, filepath.FromSlash(req.Repo))
			}
			for _, entry := range entries {
				if entry.IsDir() || !strings.Contains(strings.ToLower(entry.Name()), "mmproj") || !strings.HasSuffix(strings.ToLower(entry.Name()), ".gguf") {
					continue
				}
				candidate := filepath.Join(filepath.Dir(model), entry.Name())
				projector, readErr := localHeader(candidate)
				if readErr != nil {
					continue
				}
				compatible := strings.EqualFold(projector.Arch, "clip")
				if compatible {
					rel, relErr := filepath.Rel(root, candidate)
					if relErr == nil {
						projectors = append(projectors, filepath.ToSlash(rel))
						projectorDim := metaInt(projector.Meta, "clip.vision.projection_dim")
						if targetDim > 0 && targetEmbedding > 0 && targetDim == targetEmbedding && projectorDim == targetEmbedding && projectorDefault == "" {
							projectorDefault = filepath.ToSlash(rel)
						}
					}
				}
			}
		}
	}
	slices.Sort(projectors)
	reply(w, map[string]any{
		"contextLength": metaInt(h.Meta, h.Arch+".context_length"),
		"reasoning":     reasoning, "reasoningDefault": reasoningDefault,
		"projectors": projectors, "projectorDefault": projectorDefault,
		"repo": modelRepository(h.Meta),
	}, nil)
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
	mm := cfg.ModelManager
	placementActive := cfg.Routing.Router.Use == "capacity" && cfg.Routing.Router.Settings.Capacity != nil && cfg.Routing.Router.Settings.Capacity.Placement != nil
	if placementActive && (req.GPU != "" || len(req.GPUPools) > 0 || len(req.GPUPoolUnits) > 0) {
		return nil, errors.New("GPU and pool selections are not used in Automatic Fulcro placement; clear these selections before planning")
	}
	tpl, ok := mm.Templates[req.Template]
	if !ok {
		return nil, fmt.Errorf("unknown template %q", req.Template)
	}
	if !modelNameRe.MatchString(req.Name) {
		return nil, errors.New("model name: lowercase letters, digits, '.', '_' or '-', 2-64 chars")
	}
	if req.GPU == "auto" {
		return nil, errors.New("automatic GPU registration is not supported")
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
	seenAliases := map[string]bool{}
	for _, alias := range req.Aliases {
		if !modelNameRe.MatchString(alias) || alias == req.Name || seenAliases[alias] {
			return nil, fmt.Errorf("invalid or duplicate alias %q", alias)
		}
		if _, exists := cfg.Models[alias]; exists {
			return nil, fmt.Errorf("alias %q is already a model", alias)
		}
		if _, exists := cfg.Selectors[alias]; exists {
			return nil, fmt.Errorf("alias %q is already a selector", alias)
		}
		if real, found := cfg.RealModelName(alias); found && real != req.Name {
			return nil, fmt.Errorf("alias %q is already used by model %q", alias, real)
		}
		seenAliases[alias] = true
	}
	for _, alias := range req.ReasoningOffAliases {
		if !seenAliases[alias] {
			return nil, fmt.Errorf("reasoning-off name %q must also be an alias", alias)
		}
	}
	if cfg.Routing.Router.Use != "capacity" && !slices.Contains(fileGroups(raw), tpl.Group) {
		return nil, fmt.Errorf("template group %q does not exist in config", tpl.Group)
	}
	ctx := req.Ctx
	if ctx == 0 && !req.CtxAuto {
		ctx = tpl.DefaultCtx
	}
	if !req.CtxAuto && (ctx < 512 || ctx > tpl.MaxCtx) {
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
	if !ok || dir.Kind == "assets" {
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
	var projPath string
	var projSize int64
	if req.MMProj != "" {
		proj, err := localTargetPath(dir, req.Repo, req.MMProj)
		if err != nil {
			return nil, err
		}
		cleanProj := filepath.Clean(proj)
		fi, err := os.Stat(cleanProj)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("mmproj not downloaded: %s", filepath.Base(cleanProj))
		}
		projPath = cleanProj
		projSize = fi.Size()
	}
	needsEstimate := req.CtxAuto || req.Policy != "" && req.Policy != "manual" || placementActive
	var parts []*ggufHeader
	if needsEstimate {
		parts, _, err = localHeaders(model)
		if err != nil {
			return nil, fmt.Errorf("cannot read GGUF for registration: %w", err)
		}
	}
	if req.CtxAuto {
		ctx, err = m.chooseContext(cfg, mm, req.GPU, tpl.MaxCtx, parts, projSize, kv, tpl.Cmd+"\n"+strings.Join(req.Extra, " "), req.Policy, req.Reserve)
		if err != nil {
			return nil, err
		}
	}
	sequences := max(1, parsePlacement(tpl.Cmd+"\n"+strings.Join(req.Extra, " ")).seqs)
	maxTotalCtx := tpl.MaxCtx * sequences
	if ctx < 512 || ctx > maxTotalCtx {
		return nil, fmt.Errorf("context must be between 512 and %d (%d per request × %d parallel requests)", maxTotalCtx, tpl.MaxCtx, sequences)
	}
	args := []string{prefix, "--model", launchPath(model), "-c", strconv.Itoa(ctx), "-ctk", kv, "-ctv", kv}
	if projPath != "" {
		args = append(args, "--mmproj", launchPath(projPath))
	}
	args = append(args, req.Extra...)
	var preview *Estimate
	if req.Policy != "" && req.Policy != "manual" {
		vram, ram, _, _ := m.limits(mm)
		vram = placementVRAMBudget(cfg, req.GPU, vram)
		var flags []string
		preview, flags, err = m.proposePlacementForConfig(cfg, parts, projSize, ctx, kv, vram, ram, tpl.Cmd+"\n"+strings.Join(req.Extra, " "), req.Policy, req.Reserve)
		if err != nil {
			return nil, err
		}
		args = append(args, flags...)
	}
	p := &RegisterPlan{Estimate: preview, Name: req.Name, Group: tpl.Group, Cmd: strings.Join(args, " "), TTL: tpl.TTL, Aliases: slices.Clone(req.Aliases), ReasoningOffAliases: slices.Clone(req.ReasoningOffAliases), Ctx: ctx, ConfigSHA: sha(raw)}
	p.Sequences = max(1, parsePlacement(p.Cmd).seqs)
	p.CtxPerSlot = (ctx + p.Sequences - 1) / p.Sequences
	if cp := cfg.Routing.Router.Settings.Capacity; cfg.Routing.Router.Use == "capacity" && cp != nil && cp.Placement != nil {
		vram, ram, _, _ := m.limits(mm)
		vram = placementVRAMBudget(cfg, req.GPU, vram)
		if preview == nil {
			preview, err = estimate(parts, projSize, ctx, kv, vram, ram, tpl.Cmd+"\n"+strings.Join(req.Extra, " "))
			if err != nil {
				return nil, err
			}
			p.Estimate = preview
		}
		estimateMiB := preview.VRAMGiB * 1024
		p.PlacementSingleMiB = placementReservationMiB(estimateMiB, placementMarginMiB(cfg, req.GPU))
		if p.PlacementSingleMiB <= 0 {
			return nil, errors.New("cannot calculate placement.singleMiB without a GPU memory estimate")
		}
		if usable := int64(placementVRAMBudget(cfg, req.GPU, 0) * 1024); usable > 0 && p.PlacementSingleMiB > usable {
			return nil, fmt.Errorf("estimated model requirement including safety margin (%d MiB) exceeds usable GPU capacity (%d MiB)", p.PlacementSingleMiB, usable)
		}
	}
	if req.GPU != "" && req.GPU != "single" {
		p.GPUModels, err = m.planGPUModels(cfg, req, model, ctx, kv, projSize, p.Cmd)
		if err != nil {
			return nil, err
		}
	}
	from := req.Repo
	if from == "" {
		from = "a local file"
	}
	note := func(date string) string { return fmt.Sprintf("added by the model manager %s from %s", date, from) }
	if len(p.GPUModels) == 1 {
		p.GPUUUID = p.GPUModels[0].UUID
		if p.GPUModels[0].Pool != "" {
			usage, err := capacityPoolUnits(p.GPUModels[0].CapacityMiB, p.GPUModels[0].PoolScale)
			if err != nil {
				return nil, err
			}
			p.Capacities = map[string]int64{p.GPUModels[0].Pool: usage}
		}
		p.newRaw, p.Diff, err = insertModel(raw, p, note(time.Now().Format("2006-01-02")))
	} else {
		p.newRaw, p.Diff, err = insertModel(raw, p, note(time.Now().Format("2006-01-02")))
	}
	if err != nil {
		return nil, err
	}
	// The hash leaves out the date, so a preview stays valid past midnight.
	stable, _, err := insertModel(raw, p, note("DATE"))
	if err != nil {
		return nil, err
	}
	p.PlanSHA = sha(stable)
	return p, nil
}

func (m *Manager) chooseContext(cfg config.Config, mm config.ModelManagerConfig, selectedGPU string, templateMax int, parts []*ggufHeader, projSize int64, kv, cmd, policy string, reserve int) (int, error) {
	maxCtx := templateMax
	if len(parts) > 0 {
		if trained := metaInt(parts[0].Meta, parts[0].Arch+".context_length"); trained > 0 && trained < int64(maxCtx) {
			maxCtx = int(trained)
		}
	}
	vram, ram, _, _ := m.limits(mm)
	budget := placementVRAMBudget(cfg, selectedGPU, vram)
	if cfg.Routing.Router.Use != "capacity" || cfg.Routing.Router.Settings.Capacity == nil || cfg.Routing.Router.Settings.Capacity.Placement == nil {
		for _, gpu := range m.detected().GPUs {
			if selectedGPU != "" && selectedGPU != "single" && normalizedGPUUUID(selectedGPU) != normalizedGPUUUID(gpu.UUID) {
				continue
			}
			if gpu.VRAMMiB > 0 && (budget <= 0 || float64(gpu.VRAMMiB)/1024 < budget) {
				budget = float64(gpu.VRAMMiB) / 1024
			}
		}
	}
	if budget <= 0 {
		return 0, registerAPIError{code: "gpu_capacity_insufficient", msg: "GPU memory is unavailable for this model"}
	}
	if mm.FreeMarginPercent < 0 || mm.FreeMarginPercent >= 100 {
		return 0, errors.New("invalid modelManager.freeMarginPercent")
	}
	seqs := max(1, parsePlacement(cmd).seqs)
	var best int
	minimumPerRequest := max(512, (8192+seqs-1)/seqs)
	for _, perRequest := range contextCandidates(maxCtx, minimumPerRequest) {
		ctx := perRequest * seqs
		e, _, err := m.proposePlacementForConfig(cfg, parts, projSize, ctx, kv, budget, ram, cmd, policy, reserve)
		if err != nil {
			return 0, err
		}
		if e != nil && e.Fit != "no" && float64(placementReservationMiB(e.VRAMGiB*1024, placementMarginMiB(cfg, selectedGPU))) <= budget*1024 {
			best = ctx
		}
	}
	if best == 0 {
		return 0, registerAPIError{code: "gpu_capacity_insufficient", msg: "Model does not fit on one GPU with the minimum 8,192-token context"}
	}
	return best, nil
}

func contextCandidates(maxPerRequest int, minimum ...int) []int {
	minPerRequest := 8192
	if len(minimum) > 0 {
		minPerRequest = minimum[0]
	}
	if maxPerRequest < minPerRequest {
		return nil
	}
	set := map[int]bool{}
	for n := minPerRequest; n <= maxPerRequest; {
		set[n] = true
		intermediate := n + n/2
		if intermediate <= maxPerRequest {
			set[intermediate] = true
		}
		if n > maxPerRequest/2 {
			break
		}
		n *= 2
	}
	set[maxPerRequest] = true
	candidates := make([]int, 0, len(set))
	for value := range set {
		candidates = append(candidates, value)
	}
	sort.Ints(candidates)
	return candidates
}

func placementVRAMBudget(cfg config.Config, selectedGPU string, fallback float64) float64 {
	cp := cfg.Routing.Router.Settings.Capacity
	if cfg.Routing.Router.Use != "capacity" || cp == nil || cp.Placement == nil {
		return fallback
	}
	budget := 0.0
	for _, gpu := range cp.Placement.GPUs {
		if selectedGPU != "" && selectedGPU != "single" && normalizedGPUUUID(selectedGPU) != normalizedGPUUUID(gpu.UUID) {
			continue
		}
		usable := gpu.CapacityMiB - gpu.MarginMiB - gpu.ExternalMiB
		if usable > 0 && (budget == 0 || float64(usable)/1024 < budget) {
			budget = float64(usable) / 1024
		}
	}
	if budget == 0 {
		return fallback
	}
	return budget
}

func registerPlanPresent(cfg, expected config.Config, p *RegisterPlan, req RegisterRequest) bool {
	return reflect.DeepEqual(cfg.Models[p.Name], expected.Models[p.Name])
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
	capacityRouter := child(child(child(root, "routing"), "router"), "use")
	noGroups := capacityRouter != nil && capacityRouter.Value == "capacity"
	var members *yaml.Node
	if !noGroups {
		members = child(child(groupsNode(root), p.Group), "members")
	}
	models := child(root, "models")
	if !noGroups && (members == nil || members.ShortTag() != "!!null" && (members.Kind != yaml.SequenceNode || len(members.Content) > 0 && members.Style&yaml.FlowStyle != 0)) {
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
	if !noGroups {
		if len(members.Content) > 0 {
			memberLine = members.Content[0].Line
			gi = indentOf(memberLine)
		} else {
			memberLine, gi, err = expand(members, "members", "[]")
			if err != nil {
				return nil, "", err
			}
		}
	}
	modelText := mi + "# " + note + "\n" +
		mi + quote(p.Name) + ":\n" +
		mi + "  cmd: " + quote(p.Cmd) + "\n" +
		mi + "  ttl: " + strconv.Itoa(p.TTL) + "\n"
	if len(p.Aliases) > 0 {
		modelText += mi + "  aliases: " + inlineJSON(p.Aliases) + "\n"
	}
	if len(p.ReasoningOffAliases) > 0 {
		modelText += mi + "  filters:\n" + mi + "    setParamsByID:\n"
		for _, alias := range p.ReasoningOffAliases {
			modelText += mi + "      " + quote(alias) + ":\n" + mi + "        chat_template_kwargs:\n" + mi + "          enable_thinking: false\n"
		}
	}
	if p.PlacementSingleMiB > 0 {
		modelText += mi + "  placement:\n" + mi + "    singleMiB: " + strconv.FormatInt(p.PlacementSingleMiB, 10) + "\n"
	}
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

	inserts := map[int]string{}
	if !noGroups {
		inserts[memberLine] = gi + "- " + quote(p.Name) + "\n"
	}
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
	if !noGroups {
		g, ok := groupMap(before)[p.Group].(map[string]any)
		if !ok {
			return nil, "", errors.New("invalid group")
		}
		prev, _ := g["members"].([]any)
		g["members"] = append([]any{p.Name}, prev...)
	}
	if before["models"] == nil {
		before["models"] = map[string]any{}
	}
	wantModel := map[string]any{"cmd": p.Cmd, "ttl": p.TTL}
	if len(p.Aliases) > 0 {
		aliases := make([]any, len(p.Aliases))
		for i, alias := range p.Aliases {
			aliases[i] = alias
		}
		wantModel["aliases"] = aliases
	}
	if len(p.ReasoningOffAliases) > 0 {
		set := map[string]any{}
		for _, alias := range p.ReasoningOffAliases {
			set[alias] = map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}
		}
		wantModel["filters"] = map[string]any{"setParamsByID": set}
	}
	if p.PlacementSingleMiB > 0 {
		wantModel["placement"] = map[string]any{"singleMiB": int(p.PlacementSingleMiB)}
	}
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
		cleanP := filepath.Clean(p)
		if fi, err := os.Stat(cleanP); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("model file not downloaded: %s", filepath.Base(cleanP))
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
		escaped, _ := json.Marshal(path)
		return string(escaped)
	}
	return path
}
