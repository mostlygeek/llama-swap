package modelmanager

// Capacity routing: llama-swap's capacity router lets any set of models that
// fits the declared pools run together. The manager fills in each model's
// capacities from the same estimate it shows before a download, reading the
// local GGUF the model's command points at.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

// Pool names written to the config, in MiB.
const (
	poolVRAM = "vram"
	poolRAM  = "ram"
)

type modelCapacity struct {
	SuggestedFlags     []string         `json:"suggestedFlags,omitempty"`
	SuggestedVRAM      int64            `json:"suggestedVramMiB,omitempty"`
	SuggestedRAM       int64            `json:"suggestedRamMiB,omitempty"`
	LazyMiB            int64            `json:"lazyMiB,omitempty"`
	ID                 string           `json:"id"`
	Group              string           `json:"group"`
	VRAMMiB            int64            `json:"vramMiB"`
	RAMMiB             int64            `json:"ramMiB"`
	Current            map[string]int64 `json:"current"`
	EvictCost          int64            `json:"evictCost"`
	CPUMiB             int64            `json:"cpuMiB"` // weights and KV cache the command leaves on the CPU
	TTL                int              `json:"ttl"`    // as written in the file; -1 = globalTTL
	Ctx                int              `json:"ctx"`
	KVType             string           `json:"kvType"`
	Note               string           `json:"note,omitempty"` // why it could not be estimated
	Estimated          bool             `json:"estimated"`
	ModelFiles         []string         `json:"files,omitempty"`
	AssetBytes         int64            `json:"assetBytes,omitempty"`
	PlacementSingleMiB int64            `json:"placementSingleMiB,omitempty"`
	SuggestedSingleMiB int64            `json:"suggestedSingleMiB,omitempty"`
	PlacementSplitMiB  map[string]int64 `json:"placementSplitMiB,omitempty"`
}

// launchArgs reads what the estimate needs from a llama-server command.
func launchArgs(cmd string) (model, mmproj string, ctx int, kv string) {
	args, err := config.SanitizeCommand(cmd)
	if err != nil || len(args) == 0 || !strings.Contains(filepath.Base(args[0]), "llama-server") {
		return
	}
	kv = "f16"
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-m", "--model":
			model = args[i+1]
		case "-mm", "--mmproj":
			mmproj = args[i+1]
		case "-c", "--ctx-size":
			ctx, _ = strconv.Atoi(args[i+1])
		case "-ctk", "--cache-type-k":
			kv = args[i+1]
		}
	}
	return
}

// localCache keeps parsed headers by path, size and mtime: the Settings page
// estimates every model on each load, and some sit on a slow disk.
var localCache sync.Map

func localHeaders(first string) ([]*ggufHeader, []string, error) {
	files, err := shardPaths(first)
	if err != nil {
		return nil, nil, err
	}
	var parts []*ggufHeader
	for _, f := range files {
		h, err := localHeader(f)
		if err != nil {
			return nil, nil, err
		}
		parts = append(parts, h)
	}
	return parts, files, nil
}

func localHeader(f string) (*ggufHeader, error) {
	clean := filepath.Clean(f)
	if !filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(clean, ".."+string(filepath.Separator)) || strings.Contains(clean, string(filepath.Separator)+".."+string(filepath.Separator)) {
		return nil, errors.New("invalid path")
	}
	fi, err := os.Stat(clean)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular GGUF file")
	}
	type entry struct {
		info   os.FileInfo
		header *ggufHeader
	}
	if prev, ok := localCache.Load(clean); ok {
		e := prev.(entry)
		if os.SameFile(e.info, fi) && e.info.Size() == fi.Size() && e.info.ModTime() == fi.ModTime() {
			return e.header, nil
		}
		localCache.Delete(clean)
	}
	fh, err := os.Open(clean)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	h, err := parseGGUFHeader(fh, fi.Size())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", clean, err)
	}
	localCache.Store(clean, entry{fi, h})
	return h, nil
}

func toMiB(g float64) int64 { return int64(math.Ceil(g * 1024)) }

// capacities estimates every local GGUF model of cfg.
func (m *Manager) capacities(cfg config.Config, raw []byte, suggest bool, vram, ram float64) []modelCapacity {
	groupOf := map[string]string{}
	ttlOf := map[string]int{}
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) == nil && len(doc.Content) == 1 {
		if ms := child(doc.Content[0], "models"); ms != nil {
			for i := 0; i+1 < len(ms.Content); i += 2 {
				if t := child(ms.Content[i+1], "ttl"); t != nil {
					ttlOf[ms.Content[i].Value], _ = strconv.Atoi(t.Value)
				}
			}
		}
	}
	// Decoded, so members written as a YAML alias count too.
	for name, g := range fileGroupSpecs(raw) {
		for _, id := range g.Members {
			groupOf[id] = name
		}
	}
	var out []modelCapacity
	for id, mc := range cfg.Models {
		c := modelCapacity{ID: id, Group: groupOf[id], Current: mc.Capacities, EvictCost: mc.EvictCost, TTL: -1}
		if mc.Placement != nil {
			c.PlacementSingleMiB = mc.Placement.SingleMiB
			c.PlacementSplitMiB = mc.Placement.SplitMiB
		}
		if t, ok := ttlOf[id]; ok {
			c.TTL = t
		}
		model, mmproj, ctx, kv := launchArgs(mc.Cmd)
		c.Ctx, c.KVType = ctx, kv
		if !strings.HasSuffix(strings.ToLower(model), ".gguf") {
			c.Note = "not a llama-server GGUF model; set its capacities by hand"
			c.ModelFiles, c.AssetBytes = modelAssetFiles(mc.Cmd, cfg.ModelManager.Dirs)
			out = append(out, c)
			continue
		}
		parts, files, err := localHeaders(model)
		if err != nil {
			c.Note = err.Error()
			out = append(out, c)
			continue
		}
		var proj int64
		if fi, err := os.Stat(mmproj); mmproj != "" && err == nil {
			proj = fi.Size()
		}
		if ctx == 0 { // llama.cpp then uses the training context
			c.Ctx = int(metaInt(parts[0].Meta, parts[0].Arch+".context_length"))
		}
		e, err := estimate(parts, proj, c.Ctx, kv, 0, 0, mc.Cmd)
		if err != nil {
			c.Note = err.Error()
			out = append(out, c)
			continue
		}
		c.Estimated, c.ModelFiles = true, files
		c.VRAMMiB, c.RAMMiB = toMiB(e.VRAMGiB), toMiB(e.RAMGiB)
		c.SuggestedSingleMiB = placementReservationMiB(e.VRAMGiB*1024, placementMarginMiB(cfg, ""))
		c.CPUMiB = toMiB(e.CPUGiB + e.KVCPUGiB)
		c.LazyMiB = toMiB(e.LazyGiB)
		if suggest && e.CPUGiB > 0 {
			next, flags, err := m.moveInputs(e, parts, proj, c.Ctx, kv, vram, ram, mc.Cmd, "gpu", 5, false)
			if err == nil && len(flags) > 0 && next.Fit != "no" {
				c.SuggestedFlags = flags
				c.SuggestedVRAM = toMiB(next.VRAMGiB)
				c.SuggestedRAM = toMiB(next.RAMGiB)
			}
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func modelAssetFiles(command string, dirs []config.ModelManagerDir) ([]string, int64) {
	args, err := config.SanitizeCommand(command)
	if err != nil {
		return nil, 0
	}
	values, folders := []string{}, []string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if key, value, ok := strings.Cut(arg, "="); ok {
			arg = key
			if arg == "--models" {
				folders = append(folders, value)
			} else if slices.Contains([]string{"--diffusion-model", "--vae", "--llm", "--t5xxl", "--clip_l", "--clip_g", "--mmproj", "--model"}, arg) {
				values = append(values, value)
			}
		}
		if slices.Contains([]string{"--diffusion-model", "--vae", "--llm", "--t5xxl", "--clip_l", "--clip_g", "--mmproj", "--model"}, arg) && i+1 < len(args) {
			values = append(values, args[i+1])
		}
		if arg == "--models" && i+1 < len(args) {
			i++
			folders = append(folders, args[i])
		}
	}
	files := map[string]int64{}
	for _, value := range values {
		for _, dir := range dirs {
			if dir.Kind != "assets" {
				continue
			}
			root, err := filepath.EvalSymlinks(dir.Path)
			if err != nil {
				continue
			}
			path := value
			if !filepath.IsAbs(path) {
				path = filepath.Join(root, path)
			}
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil || within(root, resolved) != nil {
				continue
			}
			fi, err := os.Stat(resolved)
			if err == nil && fi.Mode().IsRegular() {
				files[resolved] = fi.Size()
			}
		}
	}
	for _, folder := range folders {
		for _, dir := range dirs {
			if dir.Kind != "assets" {
				continue
			}
			root, err := filepath.EvalSymlinks(dir.Path)
			if err != nil {
				continue
			}
			path := folder
			if !filepath.IsAbs(path) {
				path = filepath.Join(root, path)
			}
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil || within(root, resolved) != nil {
				continue
			}
			_ = filepath.WalkDir(resolved, func(path string, entry os.DirEntry, walkErr error) error {
				if walkErr != nil || entry.IsDir() {
					return nil
				}
				target, err := filepath.EvalSymlinks(path)
				if err != nil || within(root, target) != nil {
					return nil
				}
				fi, err := os.Stat(target)
				if err == nil && fi.Mode().IsRegular() {
					files[target] = fi.Size()
				}
				return nil
			})
		}
	}
	paths := slices.Sorted(maps.Keys(files))
	var total int64
	for _, path := range paths {
		total += files[path]
	}
	return paths, total
}

func modelAssetFolders(command string, dirs []config.ModelManagerDir) []string {
	args, err := config.SanitizeCommand(command)
	if err != nil {
		return nil
	}
	var folders []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if key, value, ok := strings.Cut(arg, "="); ok && key == "--models" {
			folders = append(folders, value)
		}
		if arg == "--models" && i+1 < len(args) {
			i++
			folders = append(folders, args[i])
		}
	}
	var out []string
	for _, folder := range folders {
		for _, dir := range dirs {
			if dir.Kind != "assets" {
				continue
			}
			root, err := filepath.EvalSymlinks(dir.Path)
			if err != nil {
				continue
			}
			path := folder
			if !filepath.IsAbs(path) {
				path = filepath.Join(root, path)
			}
			resolved, err := filepath.EvalSymlinks(path)
			if err == nil && within(root, resolved) == nil {
				out = append(out, resolved)
				break
			}
		}
	}
	return out
}

func (m *Manager) handleRoutingGet(w http.ResponseWriter, cfg config.Config, suggest bool) {
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	cfg, err = m.snapshotForReadOnly(raw, cfg)
	if err != nil {
		writeErr(w, 409, errors.New("cannot validate routing configuration"))
		return
	}
	vram, ram, _, _ := m.limits(cfg.ModelManager)
	pools := map[string]int64{}
	if c := cfg.Routing.Router.Settings.Capacity; c != nil {
		pools = c.Pools
	}
	use := cfg.Routing.Router.Use
	if use == "" {
		use = "group"
	}
	var placementRuntime any
	m.mu.RLock()
	rt := m.runtime
	m.mu.RUnlock()
	if reporter, ok := rt.(interface{ ModelManagerPlacementStatus() (map[string]any, bool) }); ok {
		if status, available := reporter.ModelManagerPlacementStatus(); available {
			placementRuntime = status
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configSha": sha(raw), "use": use, "pools": pools,
		"proposedPools": map[string]int64{poolVRAM: int64(vram * 1024), poolRAM: int64(ram * 1024)},
		"models":        m.capacities(cfg, raw, suggest, vram, ram),
		"groups":        fileGroupSpecs(raw),
		"globalTTL":     cfg.GlobalTTL,
		"placement":     placementForUI(cfg),
		"detectedGPUs":  m.detected().GPUs,
		"running": func() []string {
			m.mu.RLock()
			defer m.mu.RUnlock()
			if m.runtime == nil {
				return nil
			}
			return m.runtime.RunningModels()
		}(),
		"placementRuntime": placementRuntime,
	})
}

func placementForUI(cfg config.Config) any {
	c := cfg.Routing.Router.Settings.Capacity
	if c == nil || c.Placement == nil {
		return nil
	}
	gpus := make([]map[string]any, 0, len(c.Placement.GPUs))
	for _, gpu := range c.Placement.GPUs {
		gpus = append(gpus, map[string]any{"uuid": gpu.UUID, "capacityMiB": gpu.CapacityMiB, "capacityAuto": gpu.AutoCapacity, "marginMiB": gpu.MarginMiB, "externalMiB": gpu.ExternalMiB})
	}
	return map[string]any{"gpus": gpus}
}

// groupSpec is one group as the UI edits it; llama-swap's defaults apply
// to keys missing from the file (swap and exclusive true).
type groupSpec struct {
	Swap       bool     `json:"swap"`
	Exclusive  bool     `json:"exclusive"`
	Persistent bool     `json:"persistent"`
	Members    []string `json:"members"`
}

var groupNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// fileGroupSpecs reads the groups written in the config, legacy or under
// routing, whichever router is active.
func fileGroupSpecs(raw []byte) map[string]groupSpec {
	out := map[string]groupSpec{}
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 {
		return out
	}
	gs := groupsNode(doc.Content[0])
	if gs == nil || gs.Kind != yaml.MappingNode {
		return out
	}
	for i := 0; i+1 < len(gs.Content); i += 2 {
		var g config.GroupConfig
		if gs.Content[i+1].Decode(&g) == nil {
			out[gs.Content[i].Value] = groupSpec{g.Swap, g.Exclusive, g.Persistent, g.Members}
		}
	}
	return out
}

// groupsError checks an edited group set against the models and templates.
func groupsError(groups map[string]groupSpec, cfg config.Config) error {
	owner := map[string]string{}
	for name, g := range groups {
		if !groupNameRe.MatchString(name) {
			return fmt.Errorf("group name %q: letters, digits, '.', '_' or '-', up to 64", name)
		}
		for _, id := range g.Members {
			if _, ok := cfg.Models[id]; !ok {
				return fmt.Errorf("group %s: model %s does not exist", name, id)
			}
			if prev, dup := owner[id]; dup {
				return fmt.Errorf("model %s is in groups %s and %s", id, prev, name)
			}
			owner[id] = name
		}
	}
	for tname, t := range cfg.ModelManager.Templates {
		if _, ok := groups[t.Group]; !ok {
			return fmt.Errorf("template %s registers models into group %s; keep it or change the template first", tname, t.Group)
		}
	}
	return nil
}

type routingRequest struct {
	commands             map[string]string
	fields               map[string]map[string]string // internal, validated model edits only
	ConfigSHA            string                       `json:"configSha"`
	ConfirmPlacementExit bool                         `json:"confirmPlacementExit,omitempty"`
	Use                  string                       `json:"use"` // group | capacity; "" keeps the router
	Pools                map[string]int64             `json:"pools"`
	Models               map[string]map[string]int64  `json:"models"` // id -> {vram, ram, evictCost}, each optional
	Groups               map[string]groupSpec         `json:"groups"` // nil keeps the groups as they are
	TTLs                 map[string]int               `json:"ttls"`   // id -> seconds; -1 removes ttl (globalTTL)
	replaceCaps          map[string]bool              // internal: replace, rather than merge, a model's capacity map
}

func (m *Manager) handleRoutingPost(w http.ResponseWriter, r *http.Request, actor string) {
	var req routingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	for pool := range req.Pools {
		if pool != poolVRAM && pool != poolRAM {
			writeErr(w, 400, errors.New("only VRAM and RAM pools can be edited"))
			return
		}
	}
	if req.Use != "" && req.Use != "group" && req.Use != "capacity" {
		writeErr(w, http.StatusBadRequest, errors.New("use must be group or capacity"))
		return
	}
	for id, ttl := range req.TTLs {
		if ttl < -1 {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("ttl of %s: -1 (global), 0 (never) or seconds", id))
			return
		}
	}
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if sha(raw) != req.ConfigSHA {
		writeErr(w, http.StatusConflict, errors.New("the config changed since it was loaded; reload"))
		return
	}
	// Validate against the file Settings showed, which may not be loaded yet.
	snap, err := m.snapshot(raw)
	if err != nil {
		writeErr(w, http.StatusConflict, errors.New("cannot validate routing configuration"))
		return
	}
	placementActive := snap.Routing.Router.Use == "capacity" && snap.Routing.Router.Settings.Capacity != nil && snap.Routing.Router.Settings.Capacity.Placement != nil
	if placementActive && req.Use == "capacity" && (req.Pools != nil || req.Models != nil) {
		writeErr(w, http.StatusConflict, errors.New("Automatic Fulcro GPU placement cannot be edited as shared capacity pools; no config was changed"))
		return
	}
	if placementActive && req.Use == "group" && !req.ConfirmPlacementExit {
		writeErr(w, http.StatusConflict, errors.New("switching to Groups stops Automatic Fulcro GPU placement; confirm the change to continue"))
		return
	}
	if err := m.fragmentEdits(&req, raw, snap); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	want := req.Groups
	if want == nil {
		want = fileGroupSpecs(raw)
	} else if err := groupsError(want, snap); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	newRaw, err := setRouting(raw, req)
	if err == nil && !groupsMatch(fileGroupSpecs(newRaw), want) {
		err = errors.New("groups were not written as requested")
	}
	use := req.Use
	if use == "" {
		// Keep the router the file has, which may not be loaded yet.
		use = snap.Routing.Router.Use
	}
	check := func(c config.Config) error {
		if c.Routing.Router.Use != use {
			return fmt.Errorf("router is %q after the change", c.Routing.Router.Use)
		}
		for id, v := range req.Models {
			mc, ok := c.Models[id]
			if !ok {
				return fmt.Errorf("model %s missing after the change", id)
			}
			for k, want := range v {
				got := mc.Capacities[k]
				if k == "evictCost" {
					got = mc.EvictCost
				}
				if got != want {
					return fmt.Errorf("%s of %s not saved", k, id)
				}
			}
		}
		for id, ttl := range req.TTLs {
			want := ttl
			if ttl == -1 {
				want = c.GlobalTTL
			}
			if c.Models[id].UnloadAfter != want {
				return fmt.Errorf("ttl of %s not saved", id)
			}
		}
		return nil
	}
	if err == nil {
		var c config.Config
		if c, err = m.loadCandidate(m.configPath, newRaw); err == nil {
			err = check(c)
		}
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	t, err := m.queue.add("routing", "routing: "+use, actor, func(ctx context.Context, t *Task) (any, error) {
		releaseConfig, err := m.waitIdle(ctx, t)
		if err != nil {
			return nil, err
		}
		defer releaseConfig()
		backup, err := m.changeConfig(actor, configChange{ctx: ctx, task: t,
			action: "routing",
			edit: func(cur []byte) ([]byte, error) {
				if !bytes.Equal(cur, raw) {
					return nil, errors.New("the config changed while waiting; nothing saved")
				}
				return newRaw, nil
			},
			check:  check,
			done:   func(c config.Config) bool { return check(c) == nil },
			detail: map[string]any{"use": use, "pools": req.Pools, "models": len(req.Models), "groups": req.Groups, "ttls": req.TTLs},
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"backup": backup}, nil
	})
	if err != nil {
		writeQueueErr(w, t, err)
		return
	}
	writeJSON(w, http.StatusAccepted, t)
}

// fragmentEdits drops from req the models of -config-dir files, which can
// only be edited in their own file. Values they already have are accepted,
// so switching to Capacity works with them; a change names the file.
func (m *Manager) fragmentEdits(req *routingRequest, raw []byte, snap config.Config) error {
	inFile := map[string]bool{}
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) == nil && len(doc.Content) == 1 {
		if ms := child(doc.Content[0], "models"); ms != nil {
			for i := 0; i+1 < len(ms.Content); i += 2 {
				inFile[ms.Content[i].Value] = true
			}
		}
	}
	elsewhere := func(id, what string) error {
		if _, ok := snap.Models[id]; !ok {
			return fmt.Errorf("model %s does not exist", id)
		}
		return fmt.Errorf("model %s is defined in %s; set its %s there", id, m.fragmentWith(id), what)
	}
	for id, v := range req.Models {
		if inFile[id] {
			continue
		}
		mc := snap.Models[id]
		for k, want := range v {
			got := mc.Capacities[k]
			if k == "evictCost" {
				got = mc.EvictCost
			}
			if _, ok := snap.Models[id]; !ok || got != want {
				return elsewhere(id, k)
			}
		}
		delete(req.Models, id)
	}
	for id, ttl := range req.TTLs {
		if inFile[id] {
			continue
		}
		if ttl == -1 {
			ttl = snap.GlobalTTL
		}
		if mc, ok := snap.Models[id]; !ok || mc.UnloadAfter != ttl {
			return elsewhere(id, "ttl")
		}
		delete(req.TTLs, id)
	}
	return nil
}

// fragmentWith names the -config-dir file that defines model id.
func (m *Manager) fragmentWith(id string) string {
	if entries, err := os.ReadDir(m.configDir); err == nil && m.configDir != "" {
		for _, e := range entries {
			var f struct {
				Models map[string]any `yaml:"models"`
			}
			raw, err := os.ReadFile(filepath.Join(m.configDir, e.Name()))
			if err == nil && yaml.Unmarshal(raw, &f) == nil && f.Models[id] != nil {
				return e.Name()
			}
		}
	}
	return "a -config-dir file"
}

func groupsMatch(a, b map[string]groupSpec) bool {
	if len(a) != len(b) {
		return false
	}
	for k, g := range a {
		h, ok := b[k]
		if !ok || g.Swap != h.Swap || g.Exclusive != h.Exclusive || g.Persistent != h.Persistent || !slices.Equal(g.Members, h.Members) {
			return false
		}
	}
	return true
}

// setRouting writes capacities and evict_cost into each listed model and the
// router choice and pools into the routing block. Legacy top-level groups
// move under routing.router.settings.groups with their comments. Lines of
// other models and keys are kept as they are.
func setRouting(raw []byte, req routingRequest) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("config is not a single YAML mapping")
	}
	root := doc.Content[0]
	if _, collision := req.Pools["evictCost"]; collision {
		return nil, errors.New("capacity pool name evictCost conflicts with the model eviction-cost field")
	}
	pools := child(child(child(child(child(root, "routing"), "router"), "settings"), "capacity"), "pools")
	if child(pools, "evictCost") != nil && len(req.Models) > 0 {
		return nil, errors.New("capacity pool name evictCost conflicts with the model eviction-cost field")
	}
	lines := strings.SplitAfter(string(raw), "\n")
	ranges := topRanges(root, lines)

	// Model blocks: drop the keys being set and append them at the end of
	// each block, so other lines stay as written.
	inserts := map[int]string{} // before line n (1-based)
	drop := make([]bool, len(lines)+2)
	models := child(root, "models")
	if models == nil || models.Kind != yaml.MappingNode || models.Style&yaml.FlowStyle != 0 {
		if len(req.Models)+len(req.TTLs)+len(req.commands) > 0 {
			return nil, errors.New("models must be a block mapping")
		}
		models = &yaml.Node{Kind: yaml.MappingNode}
	}
	modelEnd := ranges["models"][1]
	for i := 0; i+1 < len(models.Content); i += 2 {
		k, v := models.Content[i], models.Content[i+1]
		keys := modelKeys(req.Models[k.Value], req.TTLs, k.Value)
		if cmd, ok := req.commands[k.Value]; ok {
			keys["cmd"] = quote(cmd)
		}
		if keys["capacities"] != "" && child(v, "capacities") != nil {
			values := map[string]int64{}
			if old := child(v, "capacities"); old != nil && !req.replaceCaps[k.Value] {
				if err := old.Decode(&values); err != nil {
					return nil, err
				}
			}
			if values == nil {
				values = map[string]int64{}
			}
			for pool, usage := range req.Models[k.Value] {
				if pool != "evictCost" {
					values[pool] = usage
				}
			}

			var node yaml.Node
			if err := node.Encode(values); err != nil {
				return nil, err
			}
			node.Style = yaml.FlowStyle
			encoded, err := yaml.Marshal(&node)
			if err != nil {
				return nil, err
			}
			keys["capacities"] = strings.TrimSpace(string(encoded))
		}
		for name, value := range req.fields[k.Value] {
			keys[name] = value
		}
		if len(keys) == 0 {
			continue
		}
		if v.Kind != yaml.MappingNode || v.Style&yaml.FlowStyle != 0 {
			return nil, fmt.Errorf("model %s is not a block mapping; edit it by hand", k.Value)
		}
		end := modelEnd
		if i+2 < len(models.Content) {
			end = keyStart(lines, models.Content[i+2].Line)
		}
		for j := 0; j+1 < len(v.Content); j += 2 {
			if _, set := keys[v.Content[j].Value]; set {
				to := end
				if j+2 < len(v.Content) {
					to = keyStart(lines, v.Content[j+2].Line)
				}
				for l := v.Content[j].Line; l < to; l++ {
					drop[l] = true
				}
			}
		}
		for end-1 > k.Line && strings.TrimSpace(lines[end-2]) == "" {
			end--
		}
		ind := strings.Repeat(" ", v.Content[0].Column-1)
		for _, name := range []string{"capacities", "evict_cost", "ttl", "name", "description", "aliases", "filters", "env", "cmd", "capabilities", "unlisted", "concurrencyLimit", "placement"} {
			if val := keys[name]; val != "" {
				inserts[end] += ind + name + ": " + val + "\n"
			}
		}
	}
	for id := range req.Models {
		if child(models, id) == nil {
			return nil, fmt.Errorf("model %s is not in the config file", id)
		}
	}
	for id := range req.TTLs {
		if child(models, id) == nil {
			return nil, fmt.Errorf("model %s is not in the config file", id)
		}
	}

	// Routing block, rebuilt as a node, only when the router or the groups
	// change; legacy top-level groups move into it then.
	if req.Use != "" || req.Groups != nil || len(req.Pools) > 0 {
		routing := child(root, "routing")
		if routing == nil {
			routing = &yaml.Node{Kind: yaml.MappingNode}
		}
		if legacy := child(root, "groups"); legacy != nil {
			if child(child(child(routing, "router"), "settings"), "groups") != nil {
				return nil, errors.New("groups are set both at the top level and under routing; edit by hand")
			}
			r := ensureMap(ensureMap(routing, "router"), "settings")
			setKey(r, "groups", legacy)
			for l := ranges["groups"][0]; l < ranges["groups"][1]; l++ {
				drop[l] = true
			}
		}
		router := ensureMap(routing, "router")
		if req.Use != "" {
			setKey(router, "use", &yaml.Node{Kind: yaml.ScalarNode, Value: req.Use})
		}
		if req.Groups != nil {
			setGroups(ensureMap(ensureMap(router, "settings"), "groups"), req.Groups)
		}
		if len(req.Pools) > 0 {
			pools := ensureMap(ensureMap(ensureMap(router, "settings"), "capacity"), "pools")
			pools.Style = yaml.FlowStyle
			poolNames := make([]string, 0, len(req.Pools))
			for pool := range req.Pools {
				poolNames = append(poolNames, pool)
			}
			slices.Sort(poolNames)
			for _, pool := range poolNames {
				setKey(pools, pool, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(req.Pools[pool], 10)})
			}
			setKey(ensureMap(ensureMap(router, "settings"), "capacity"), "pools", pools)
		}
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "routing"}, routing}}); err != nil {
			return nil, err
		}
		if rr, ok := ranges["routing"]; ok {
			for l := rr[0]; l < rr[1]; l++ {
				drop[l] = true
			}
			inserts[rr[0]] += buf.String()
		} else {
			inserts[len(lines)+1] += "\n" + buf.String()
		}
	}

	var out strings.Builder
	for i := 1; i <= len(lines)+1; i++ {
		// A last line without a newline must not run into an insertion.
		if s := out.String(); inserts[i] != "" && s != "" && !strings.HasSuffix(s, "\n") {
			out.WriteString("\n")
		}
		out.WriteString(inserts[i])
		if i <= len(lines) && !drop[i] {
			out.WriteString(lines[i-1])
		}
	}
	return []byte(out.String()), nil
}

// modelKeys renders the keys to set on one model; an empty value removes the
// key (ttl -1 falls back to globalTTL).
func modelKeys(caps map[string]int64, ttls map[string]int, id string) map[string]string {
	keys := map[string]string{}
	var poolMap yaml.Node
	poolMap.Kind = yaml.MappingNode
	poolMap.Style = yaml.FlowStyle
	poolNames := make([]string, 0, len(caps))
	for _, pool := range []string{poolVRAM, poolRAM} {
		if _, ok := caps[pool]; ok {
			poolNames = append(poolNames, pool)
		}
	}
	var extra []string
	for pool := range caps {
		if pool != "evictCost" && pool != poolVRAM && pool != poolRAM {
			extra = append(extra, pool)
		}
	}
	slices.Sort(extra)
	poolNames = append(poolNames, extra...)
	for _, p := range poolNames {
		poolMap.Content = append(poolMap.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: p},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.FormatInt(caps[p], 10)})
	}
	if len(poolMap.Content) > 0 {
		encoded, _ := yaml.Marshal(&poolMap)
		keys["capacities"] = strings.TrimSpace(string(encoded))
	}
	if v, ok := caps["evictCost"]; ok {
		keys["evict_cost"] = strconv.FormatInt(v, 10)
	}
	if t, ok := ttls[id]; ok {
		keys["ttl"] = ""
		if t >= 0 {
			keys["ttl"] = strconv.Itoa(t)
		}
	}
	return keys
}

// keyStart moves a key's line up over the comments right above it.
func keyStart(lines []string, line int) int {
	for line > 1 && strings.HasPrefix(strings.TrimSpace(lines[line-2]), "#") {
		line--
	}
	return line
}

// topRanges maps each top-level key to its [first, end) lines, comments above
// the next key excluded and trailing blank lines kept outside.
func topRanges(root *yaml.Node, lines []string) map[string][2]int {
	out := map[string][2]int{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		end := len(lines) + 1
		if i+2 < len(root.Content) {
			end = keyStart(lines, root.Content[i+2].Line)
		}
		from := root.Content[i].Line
		for end-1 > from && strings.TrimSpace(lines[end-2]) == "" {
			end--
		}
		out[root.Content[i].Value] = [2]int{from, end}
	}
	return out
}

func ensureMap(n *yaml.Node, key string) *yaml.Node {
	if c := child(n, key); c != nil && c.Kind == yaml.MappingNode {
		return c
	}
	c := &yaml.Node{Kind: yaml.MappingNode}
	setKey(n, key, c)
	return c
}

func setKey(n *yaml.Node, key string, v *yaml.Node) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			n.Content[i+1] = v
			return
		}
	}
	n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, v)
}

// setGroups edits the groups mapping in place so the comments of groups that
// stay are kept; removed groups go, new ones are appended by name.
func setGroups(gs *yaml.Node, groups map[string]groupSpec) {
	var kept []*yaml.Node
	seen := map[string]bool{}
	for i := 0; i+1 < len(gs.Content); i += 2 {
		if _, ok := groups[gs.Content[i].Value]; ok {
			kept = append(kept, gs.Content[i], gs.Content[i+1])
			seen[gs.Content[i].Value] = true
		}
	}
	gs.Content = kept
	names := make([]string, 0, len(groups))
	for n := range groups {
		if !seen[n] {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		gs.Content = append(gs.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: n, Style: yaml.DoubleQuotedStyle}, &yaml.Node{Kind: yaml.MappingNode})
	}
	boolNode := func(b bool) *yaml.Node {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(b)}
	}
	for i := 0; i+1 < len(gs.Content); i += 2 {
		g, n := groups[gs.Content[i].Value], gs.Content[i+1]
		if n.Kind != yaml.MappingNode {
			n.Kind, n.Content, n.Value, n.Tag = yaml.MappingNode, nil, "", ""
		}
		n.Style = 0
		setKey(n, "swap", boolNode(g.Swap))
		setKey(n, "exclusive", boolNode(g.Exclusive))
		if g.Persistent || child(n, "persistent") != nil {
			setKey(n, "persistent", boolNode(g.Persistent))
		}
		members := &yaml.Node{Kind: yaml.SequenceNode}
		for _, id := range g.Members {
			members.Content = append(members.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: id, Style: yaml.DoubleQuotedStyle})
		}
		if len(g.Members) == 0 {
			members.Style = yaml.FlowStyle
		}
		setKey(n, "members", members)
	}
}
