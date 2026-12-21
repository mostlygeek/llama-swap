package router

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
)

const placementBytesPerMiB = int64(1 << 20)

const placementGPUHeader = "X-Llama-Swap-GPU"

func placementInferenceRequest(r *http.Request) bool {
	if r.Method != http.MethodPost && !(r.Method == http.MethodGet && r.URL.Path == "/v1/realtime") {
		return false
	}
	switch r.URL.Path {
	case "/v1/chat/completions", "/v1/responses", "/v1/completions", "/v1/messages", "/v1/realtime",
		"/completion", "/infill", "/v1/embeddings", "/rerank", "/reranking", "/v1/rerank", "/v1/reranking",
		"/v1/images/generations", "/sdapi/v1/txt2img", "/v1/images/edits", "/sdapi/v1/img2img",
		"/v1/audio/speech", "/v1/audio/transcriptions", "/v1/systemone", "/v1/tasks/run",
		"/chat/completions", "/responses", "/completions", "/messages", "/embeddings":
		return true
	default:
		return false
	}
}

// StripPlacementGPUOverride removes placement-only metadata before a request
// leaves this process through a peer.
func StripPlacementGPUOverride(r *http.Request) {
	r.Header.Del(placementGPUHeader)
	r.Header.Del(contextTokensHeader)
}

func placementGPUOverride(r *http.Request, enabled bool) (mode string, gpus []string, status int, err error) {
	values := r.Header.Values(placementGPUHeader)
	r.Header.Del(placementGPUHeader)
	if len(values) == 0 {
		return "", nil, 0, nil
	}
	if len(values) != 1 || !enabled {
		return "", nil, http.StatusBadRequest, fmt.Errorf("%s must appear once on a capacity placement request", placementGPUHeader)
	}
	if !canOverridePlacementGPU(r) {
		return "", nil, http.StatusForbidden, fmt.Errorf("%s requires a credential with allowHeaderFlag: %s", placementGPUHeader, auth.FlagGPU)
	}
	value := strings.TrimSpace(values[0])
	switch {
	case value == "auto":
		return "auto", nil, 0, nil
	case strings.HasPrefix(value, "prefer:") || strings.HasPrefix(value, "force:"):
		mode, uuid, _ := strings.Cut(value, ":")
		if !validPlacementUUID(uuid) {
			return "", nil, http.StatusBadRequest, fmt.Errorf("%s requires a GPU UUID", placementGPUHeader)
		}
		return mode, []string{uuid}, 0, nil
	case strings.HasPrefix(value, "split:"):
		parts := strings.Split(strings.TrimPrefix(value, "split:"), ",")
		seen := map[string]bool{}
		for _, uuid := range parts {
			if !validPlacementUUID(uuid) || seen[uuid] {
				return "", nil, http.StatusBadRequest, fmt.Errorf("%s has an invalid or duplicate GPU UUID", placementGPUHeader)
			}
			seen[uuid] = true
		}
		if len(parts) < 2 {
			return "", nil, http.StatusBadRequest, fmt.Errorf("split override requires at least two GPU UUIDs")
		}
		return "split", parts, 0, nil
	case strings.HasPrefix(value, "instance:"):
		instance := strings.TrimPrefix(value, "instance:")
		if !validPlacementInstance(instance) {
			return "", nil, http.StatusBadRequest, fmt.Errorf("%s has an invalid instance ID", placementGPUHeader)
		}
		return "instance", []string{instance}, 0, nil
	default:
		return "", nil, http.StatusBadRequest, fmt.Errorf("%s has an unsupported value", placementGPUHeader)
	}
}

func validPlacementInstance(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.#/", r)) {
			return false
		}
	}
	return true
}

func validPlacementUUID(value string) bool {
	if len(value) != 40 || !strings.HasPrefix(value, "GPU-") {
		return false
	}
	for _, r := range value[4:] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F' || r == '-') {
			return false
		}
	}
	return true
}

// placementGPUList converts validated per-GPU MiB budgets into the planner's
// byte-based snapshot. The configured UUID order is frozen as the stable rank
// so every later decision and launch uses the same GPU identities.
func placementGPUList(placement *config.PlacementConfig) []scheduler.GPU {
	gpus := make([]scheduler.GPU, len(placement.GPUs))
	for i, gpu := range placement.GPUs {
		gpus[i] = scheduler.GPU{
			UUID:         gpu.UUID,
			Rank:         i,
			Capacity:     gpu.CapacityMiB * placementBytesPerMiB,
			Margin:       gpu.MarginMiB * placementBytesPerMiB,
			External:     gpu.ExternalMiB * placementBytesPerMiB,
			AutoCapacity: gpu.AutoCapacity,
		}
	}
	return gpus
}

// placementAliases maps every name a request may use to its canonical model:
// explicit aliases plus filters.setParamsByID keys, which config loading also
// registers as aliases. Conflicting definitions are rejected instead of being
// resolved by map iteration order.
func placementAliases(models map[string]config.ModelConfig) (map[string]string, error) {
	type aliasPair struct{ alias, canonical string }
	var pairs []aliasPair
	for id, model := range models {
		for _, alias := range model.Aliases {
			pairs = append(pairs, aliasPair{alias: alias, canonical: id})
		}
		for alias := range model.Filters.SetParamsByID {
			if alias != id {
				pairs = append(pairs, aliasPair{alias: alias, canonical: id})
			}
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].alias != pairs[j].alias {
			return pairs[i].alias < pairs[j].alias
		}
		return pairs[i].canonical < pairs[j].canonical
	})

	aliases := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		if pair.alias == "" {
			return nil, fmt.Errorf("model %q has an empty alias", pair.canonical)
		}
		if _, canonical := models[pair.alias]; canonical {
			return nil, fmt.Errorf("model %q alias %q conflicts with an existing model ID", pair.canonical, pair.alias)
		}
		if existing, ok := aliases[pair.alias]; ok {
			if existing == pair.canonical {
				continue
			}
			return nil, fmt.Errorf("alias %q is defined by both model %q and model %q", pair.alias, existing, pair.canonical)
		}
		aliases[pair.alias] = pair.canonical
	}
	return aliases, nil
}

// placementReplicaIDs returns the sorted canonical IDs that opted into a
// second process copy.
func placementReplicaIDs(models map[string]config.ModelConfig) []string {
	var ids []string
	for id, model := range models {
		if model.Placement != nil && model.Placement.MaxReplicas >= 2 {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// placementSignature commits to the effective command and environment without
// revealing either. Env values may hold secrets, so only the digest is kept.
func placementSignature(model config.ModelConfig) (scheduler.ProcessSignature, error) {
	args, err := model.SanitizedCommand()
	if err != nil {
		return scheduler.ProcessSignature{}, fmt.Errorf("sanitizing command: %w", err)
	}
	hash := sha256.New()
	var length [8]byte
	writeValues := func(kind string, values []string) {
		hash.Write([]byte(kind))
		for _, value := range values {
			binary.LittleEndian.PutUint64(length[:], uint64(len(value)))
			hash.Write(length[:])
			hash.Write([]byte(value))
		}
	}
	writeValues("cmd", args)
	writeValues("env", model.Env)
	return scheduler.ProcessSignature{Options: "sha256:" + hex.EncodeToString(hash.Sum(nil))}, nil
}

// placementSplitVector converts configured SplitMiB entries into the complete
// byte vector indexed by the frozen configured GPU order. Keys are sorted only
// to make validation errors deterministic; the vector never depends on map
// iteration order.
func placementSplitVector(splitMiB map[string]int64, gpus []scheduler.GPU) ([]int64, error) {
	if len(splitMiB) == 0 {
		return nil, nil
	}
	positions := make(map[string]int, len(gpus))
	for i, gpu := range gpus {
		positions[gpu.UUID] = i
	}
	uuids := make([]string, 0, len(splitMiB))
	for uuid := range splitMiB {
		uuids = append(uuids, uuid)
	}
	sort.Strings(uuids)

	vector := make([]int64, len(gpus))
	for _, uuid := range uuids {
		position, ok := positions[uuid]
		if !ok {
			return nil, fmt.Errorf("splitMiB references unknown GPU %q", uuid)
		}
		mib := splitMiB[uuid]
		if mib <= 0 {
			return nil, fmt.Errorf("splitMiB.%s must be a positive integer", uuid)
		}
		if mib > math.MaxInt64/placementBytesPerMiB {
			return nil, fmt.Errorf("splitMiB.%s overflows byte conversion", uuid)
		}
		vector[position] = mib * placementBytesPerMiB
	}
	return vector, nil
}

// placementMode reports whether this router runs the capacity placement
// scheduler. Only that mode interprets the context override header; every
// other router keeps forwarding the header untouched.
func placementMode(conf config.Config) bool {
	capacity := conf.Routing.Router.Settings.Capacity
	return conf.Routing.Router.Use == "capacity" && capacity != nil && capacity.Placement != nil
}

// placementContextLimit returns the per-request context cap configured for
// modelID. A model without placement keeps overrides disabled.
func placementContextLimit(models map[string]config.ModelConfig, modelID string) int {
	model, ok := models[modelID]
	if !ok || model.Placement == nil {
		return 0
	}
	return model.Placement.MaxContextTokens
}

// placementContextRefusal consumes the context override header and reports the
// requested token count, or the HTTP status and error that must refuse the
// request. The header is always deleted, including when overrides are disabled,
// so it can never reach an upstream.
//
// A non-empty header is refused with 400 when malformed or disabled, and with
// 403 when the caller lacks a credential or the context-tokens flag grant. A
// valid authorized override is returned as requested tokens; the caller decides
// whether it can be honored.
func placementContextRefusal(r *http.Request, maxTokens int) (tokens, status int, err error) {
	values := r.Header.Values(contextTokensHeader)
	tokens, err = placementContextRequest(r, maxTokens)
	if err == nil {
		return tokens, 0, nil
	}
	status = http.StatusBadRequest
	if len(values) == 1 && values[0] != "" && maxTokens > 0 && !canOverrideContextTokens(r) {
		status = http.StatusForbidden
	}
	return 0, status, err
}

// newPlacementConfig assembles the scheduler's opt-in placement configuration
// from config that ValidateCapacity already accepted. A model's split demand
// is passed as a complete vector in configured GPU order so the planner and the
// launch layer agree on every GPU's bytes.
func newPlacementConfig(conf config.Config, gpus []scheduler.GPU) (scheduler.PlacementConfig, error) {
	placement := conf.Routing.Router.Settings.Capacity.Placement
	aliases, err := placementAliases(conf.Models)
	if err != nil {
		return scheduler.PlacementConfig{}, err
	}

	models := make(map[string]scheduler.PlacementModel, len(conf.Models))
	for id, model := range conf.Models {
		if model.Placement == nil {
			return scheduler.PlacementConfig{}, fmt.Errorf("model %q: placement is required when capacity placement is active", id)
		}
		signature, err := placementSignature(model)
		if err != nil {
			return scheduler.PlacementConfig{}, fmt.Errorf("model %q: %w", id, err)
		}
		split, err := placementSplitVector(model.Placement.SplitMiB, gpus)
		if err != nil {
			return scheduler.PlacementConfig{}, fmt.Errorf("model %q: %w", id, err)
		}
		models[id] = scheduler.PlacementModel{
			Request: scheduler.Request{
				LogicalID: id,
				Signature: signature,
				Single:    model.Placement.SingleMiB * placementBytesPerMiB,
				Split:     split,
			},
			Protected:             model.Placement.Protected,
			Slots:                 placementSlots(model),
			Policy:                schedulerPolicy(model.Placement.Policy),
			MaxReplicas:           model.Placement.MaxReplicas,
			ReplicaMinSavings:     time.Duration(model.Placement.ReplicaMinSavingsSeconds) * time.Second,
			ReplicaQueueThreshold: model.Placement.ReplicaQueueThreshold,
			ReplicaTTL:            time.Duration(model.Placement.ReplicaTTLSeconds) * time.Second,
			TTL:                   time.Duration(model.UnloadAfter) * time.Second,
			UnloadTimeout:         time.Duration(model.UnloadTimeout) * time.Second,
		}
		if _, explicitSplit := process.ManualSplitMode(model); explicitSplit {
			policy := model.Placement.Policy
			if policy != nil && policy.Mode != "auto" && policy.Mode != "split" {
				return scheduler.PlacementConfig{}, fmt.Errorf("model %q: --split-mode conflicts with placement.policy.mode %q", id, policy.Mode)
			}
			if policy == nil || policy.Mode == "auto" {
				uuids := make([]string, 0, len(model.Placement.SplitMiB))
				for uuid := range model.Placement.SplitMiB {
					uuids = append(uuids, uuid)
				}
				sort.Strings(uuids)
				placementModel := models[id]
				placementModel.Policy = scheduler.PlacementPolicy{Mode: "split", GPUs: uuids}
				models[id] = placementModel
			}
		}
	}

	return scheduler.PlacementConfig{
		Models:                    models,
		Aliases:                   aliases,
		Clock:                     time.Now,
		GPUs:                      func() []scheduler.GPU { return append([]scheduler.GPU(nil), gpus...) },
		UtilizationMaxAge:         time.Duration(placement.LoadMaxAgeSeconds) * time.Second,
		QueueTimeout:              time.Duration(placement.QueueTimeoutSeconds) * time.Second,
		EvictionPolicy:            placement.EvictionPolicy,
		MaxQueuedRequestsPerModel: placement.MaxQueuedRequestsPerModel,
	}, nil
}

func placementSlots(model config.ModelConfig) int {
	args, err := model.SanitizedCommand()
	if err != nil {
		return model.ConcurrencyLimit
	}
	lastValue := ""
	found := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-np" || args[i] == "--parallel":
			found = true
			lastValue = ""
			if i+1 < len(args) {
				i++
				lastValue = args[i]
			}
		case strings.HasPrefix(args[i], "-np="):
			found = true
			lastValue = strings.TrimPrefix(args[i], "-np=")
		case strings.HasPrefix(args[i], "--parallel="):
			found = true
			lastValue = strings.TrimPrefix(args[i], "--parallel=")
		}
	}
	if n, parseErr := strconv.Atoi(lastValue); found && parseErr == nil && n > 0 {
		return n
	}
	if model.ConcurrencyLimit > 0 {
		return model.ConcurrencyLimit
	}
	return 10
}

func (b *baseRouter) recordPlacementMemory(modelID string, vector []int64) {
	expected := make(map[string]int64, len(vector))
	for i, bytes := range vector {
		if i < len(b.placementGPUs) && bytes > 0 {
			expected[b.placementGPUs[i].UUID] = bytes
		}
	}
	b.placementMu.Lock()
	if b.placementMemory == nil {
		b.placementMemory = make(map[string]map[string]int64)
	}
	b.placementMemory[modelID] = expected
	b.placementMu.Unlock()
}

func (b *baseRouter) clearPlacementMemory(modelID string) {
	b.placementMu.Lock()
	delete(b.placementMemory, modelID)
	b.placementMu.Unlock()
}

func (b *baseRouter) expectedPlacementMemory() map[string]map[string]int64 {
	b.placementMu.Lock()
	out := make(map[string]map[string]int64, len(b.placementMemory))
	for id, expected := range b.placementMemory {
		copyExpected := make(map[string]int64, len(expected))
		for uuid, bytes := range expected {
			copyExpected[uuid] = bytes
		}
		out[id] = copyExpected
	}
	b.placementMu.Unlock()

	for id := range out {
		proc, ok := b.processes[id]
		if !ok {
			delete(out, id)
			continue
		}
		current, ok := proc.(interface{ CurrentPID() int })
		if !ok || current.CurrentPID() <= 0 {
			delete(out, id)
		}
	}
	return out
}

func schedulerPolicy(policy *config.ManualPlacementPolicy) scheduler.PlacementPolicy {
	if policy == nil {
		return scheduler.PlacementPolicy{Mode: "auto"}
	}
	return scheduler.PlacementPolicy{Mode: policy.Mode, GPUs: append([]string(nil), policy.GPUs...)}
}

// StartPlacement implements scheduler.PlacementEffects. It keeps StartSwap's
// shutdown and start-gate barrier: the gate runs before anything is launched,
// and the returned function cancels the load and blocks until its goroutine has
// exited, without depending on OnSwapDone.
func (b *baseRouter) StartPlacement(modelID string, generation uint64, plan scheduler.Decision) func() {
	ctx, cancel := context.WithCancel(b.shutdownCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if gate := b.startGate.Load(); gate != nil {
			if err := (*gate)(); err != nil {
				b.reportSwapDone(ctx, modelID, generation, err)
				return
			}
		}
		for _, uuid := range plan.GPUs {
			if b.gpuStartBlocked(b.logicalPlacementID(modelID), uuid) {
				b.reportSwapDone(ctx, modelID, generation, scheduler.PlacementDecisionError{Model: b.logicalPlacementID(modelID), Reason: scheduler.ReasonCircuitOpen, Detail: "GPU " + uuid + " is blocked for 60 seconds after repeated start failures"})
				return
			}
		}
		err := b.doPlacement(ctx, modelID, generation, plan)
		if err == nil {
			b.resetGPUStartFailures(b.logicalPlacementID(modelID), plan.GPUs)
		} else if ctx.Err() == nil {
			b.recordGPUStartFailure(b.logicalPlacementID(modelID), plan.GPUs)
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// doPlacement launches exactly the planned process and reports the generation
// only once it is ready or its cleanup is verified. A failed or cancelled
// placement never falls back to an unplaced launch.
func (b *baseRouter) doPlacement(ctx context.Context, modelID string, generation uint64, plan scheduler.Decision) error {
	placement, err := b.gpuPlacement(plan)
	if err != nil {
		b.logger.Warnf("%s: placement for %s failed: %v", b.name, modelID, err)
		b.reportSwapDone(ctx, modelID, generation, err)
		return err
	}
	target, ok := b.processes[modelID]
	if !ok {
		err := fmt.Errorf("%s: placement model %s is not handled", b.name, modelID)
		b.reportSwapDone(ctx, modelID, generation, err)
		return err
	}
	starter, ok := target.(interface {
		EnsureReadyPlaced(context.Context, time.Duration, process.GPUPlacement) error
	})
	if !ok {
		err := fmt.Errorf("%s: process for %s does not support GPU placement", b.name, modelID)
		b.reportSwapDone(ctx, modelID, generation, err)
		return err
	}

	err = starter.EnsureReadyPlaced(ctx, b.healthCheckTimeout(), placement)
	if err == nil {
		b.recordPlacementMemory(modelID, plan.Vector)
		b.reportSwapDone(ctx, modelID, generation, nil)
		return nil
	}
	b.clearPlacementMemory(modelID)
	// A failed start can still own a live child: cancellation may have
	// returned to us while the process loop was starting it, and a ready
	// process with a different placement is not settled either. Stop joins
	// the start (the loop aborts it) before the generation is reported.
	if state := target.State(); state != process.StateStopped && state != process.StateShutdown {
		b.stopPlacement(target, modelID)
	}
	if ctx.Err() != nil {
		b.reportSwapDone(ctx, modelID, generation, ctx.Err())
		return ctx.Err()
	}
	b.logger.Warnf("%s: starting %s failed: %v", b.name, modelID, err)
	b.reportSwapDone(ctx, modelID, generation, err)
	return err
}

// stopPlacement tears down a child whose placement generation is being
// abandoned and checks that it really reached a settled state.
func (b *baseRouter) stopPlacement(target process.Process, modelID string) {
	if err := target.Stop(b.unloadTimeout(modelID)); err != nil {
		b.logger.Warnf("%s: stopping cancelled placement of %s failed: %v", b.name, modelID, err)
	}
	if state := target.State(); state != process.StateStopped && state != process.StateShutdown {
		b.logger.Warnf("%s: cancelled placement of %s left process in state %s", b.name, modelID, state)
	}
}

// gpuPlacement translates one planner decision into the exact immutable GPU
// identities and byte budgets handed to the process. Only direct single-GPU and
// direct split loads are supported; eviction plans are launched through their
// own path, and anything else is an explicit error. It never degrades to an
// unplaced launch.
func (b *baseRouter) gpuPlacement(plan scheduler.Decision) (process.GPUPlacement, error) {
	if plan.Action != scheduler.ActionLoad {
		return process.GPUPlacement{}, fmt.Errorf("placement action %q is not a load", plan.Action)
	}
	switch plan.Reason {
	case scheduler.ReasonDirectSingle, scheduler.ReasonDirectSplit:
	default:
		return process.GPUPlacement{}, fmt.Errorf("placement plan %q is not supported: only direct single-GPU and split loads are implemented", plan.Reason)
	}
	if len(plan.Victims) != 0 {
		return process.GPUPlacement{}, fmt.Errorf("placement plan with %d victims is not supported", len(plan.Victims))
	}
	if len(plan.Vector) != len(b.placementGPUs) {
		return process.GPUPlacement{}, fmt.Errorf("placement vector has %d entries, want %d", len(plan.Vector), len(b.placementGPUs))
	}

	if plan.Reason == scheduler.ReasonDirectSingle {
		if len(plan.GPUs) != 1 {
			return process.GPUPlacement{}, fmt.Errorf("placement reason %q does not allow a split placement across %d GPUs", plan.Reason, len(plan.GPUs))
		}
		uuid := plan.GPUs[0]
		matched := -1
		for i, gpu := range b.placementGPUs {
			if gpu.UUID == uuid {
				matched = i
				continue
			}
			if plan.Vector[i] != 0 {
				return process.GPUPlacement{}, fmt.Errorf("placement reserves bytes on unplanned GPU %s", gpu.UUID)
			}
		}
		if matched < 0 {
			return process.GPUPlacement{}, fmt.Errorf("placement references unknown GPU %q", uuid)
		}
		if plan.Vector[matched] <= 0 {
			return process.GPUPlacement{}, fmt.Errorf("placement reserves %d bytes on GPU %s", plan.Vector[matched], uuid)
		}
		return process.GPUPlacement{UUIDs: []string{uuid}, Bytes: []int64{plan.Vector[matched]}, Context: plan.Context}, nil
	}

	positions := make(map[string]int, len(b.placementGPUs))
	for i, gpu := range b.placementGPUs {
		if _, duplicate := positions[gpu.UUID]; duplicate {
			return process.GPUPlacement{}, fmt.Errorf("configured GPU %q appears more than once", gpu.UUID)
		}
		positions[gpu.UUID] = i
	}
	referenced := make(map[string]bool, len(plan.GPUs))
	for _, uuid := range plan.GPUs {
		if referenced[uuid] {
			return process.GPUPlacement{}, fmt.Errorf("placement references GPU %q more than once", uuid)
		}
		referenced[uuid] = true
		if _, ok := positions[uuid]; !ok {
			return process.GPUPlacement{}, fmt.Errorf("placement references unknown GPU %q", uuid)
		}
	}

	var uuids []string
	var budgets []int64
	for i, gpu := range b.placementGPUs {
		switch bytes := plan.Vector[i]; {
		case bytes < 0:
			return process.GPUPlacement{}, fmt.Errorf("placement reserves negative bytes on GPU %s", gpu.UUID)
		case bytes > 0:
			uuids = append(uuids, gpu.UUID)
			budgets = append(budgets, bytes)
		}
	}
	if len(uuids) < 2 {
		return process.GPUPlacement{}, fmt.Errorf("direct split placement spans %d GPUs, want at least two", len(uuids))
	}
	if !slices.Equal(uuids, plan.GPUs) {
		return process.GPUPlacement{}, fmt.Errorf("placement GPUs %v do not match the positive vector entries %v in configured order", plan.GPUs, uuids)
	}
	return process.GPUPlacement{UUIDs: uuids, Bytes: budgets, Context: plan.Context}, nil
}
