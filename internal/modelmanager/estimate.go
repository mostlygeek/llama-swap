package modelmanager

import (
	"fmt"
	"sort"
	"strings"
)

const gib = float64(1 << 30)

// Estimate is an upper-bound memory estimate for one quant at one context,
// with every tensor placed the way llama.cpp would place it for the
// template's command line.
type Estimate struct {
	Arch         string   `json:"arch"`
	WeightsGiB   float64  `json:"weightsGiB"`
	GPUGiB       float64  `json:"gpuWeightsGiB"`
	CPUGiB       float64  `json:"cpuWeightsGiB"`
	CPUMapped    bool     `json:"cpuMapped"` // CPU weights are memory-mapped, not copied to RAM
	CPUTensors   []string `json:"cpuTensors"`
	LazyGiB      float64  `json:"lazyGiB"`     // read from disk on demand: page cache only
	HostCopyGiB  float64  `json:"hostCopyGiB"` // RAM copy of GPU tables CUDA cannot gather from
	KVGiB        float64  `json:"kvGiB"`
	KVCPUGiB     float64  `json:"kvCpuGiB"`
	MMProjGiB    float64  `json:"mmprojGiB"`
	MMProjCPU    bool     `json:"mmprojCpu"`
	ComputeGiB   float64  `json:"computeGiB"`
	VRAMGiB      float64  `json:"vramGiB"`
	RAMGiB       float64  `json:"ramGiB"`
	Layers       int      `json:"layers"`
	GPULayers    int      `json:"gpuLayers"`
	Placement    []string `json:"placement"` // the flags of the command that decided it
	Ctx          int      `json:"ctx"`
	KVType       string   `json:"kvType"`
	Fit          string   `json:"fit"` // ok | tight | no
	Reasons      []string `json:"reasons"`
	TrainCtx     int64    `json:"trainCtx"`
	AttnLayers   int      `json:"attnLayers"`
	KVBytesToken int64    `json:"kvBytesPerToken"`
}

// Fixed allowances for compute buffers and host-side runtime; deliberately
// generous because the estimate gates a download onto a shared GPU.
const (
	computeOverheadGiB = 1.0
	hostOverheadGiB    = 0.75
	mtpScratchMiB      = 256
)

var kvBytesPerElem = map[string]float64{"f16": 2, "bf16": 2, "f32": 4, "q8_0": 34.0 / 32, "q4_0": 18.0 / 32, "q4_1": 20.0 / 32, "q5_0": 22.0 / 32, "q5_1": 24.0 / 32}

func metaInt(m map[string]any, key string) int64 {
	if v, ok := m[key]; ok {
		return toInt64(v)
	}
	return 0
}

// estimate combines the headers of every shard of a quant. The first shard
// carries the metadata. cmd is the template's llama-server command.
func estimate(parts []*ggufHeader, mmprojBytes int64, ctx int, kvType string, vramLimit, ramLimit float64, cmd string) (*Estimate, error) {
	if len(parts) == 0 {
		return nil, fmt.Errorf("no GGUF headers")
	}
	bpe, ok := kvBytesPerElem[kvType]
	if !ok {
		return nil, fmt.Errorf("unsupported KV cache type %q", kvType)
	}
	meta := parts[0].Meta
	arch := parts[0].Arch
	pl := parsePlacement(cmd)
	e := &Estimate{Arch: arch, Ctx: ctx, KVType: kvType, CPUMapped: pl.mapped, MMProjCPU: pl.mmprojCPU, Placement: pl.flags}
	e.Reasons = append(e.Reasons, pl.notes...)

	count := metaInt(meta, arch+".block_count")
	if count < 0 || count > maxLayers || ctx < 0 || ctx > 1<<26 || pl.seqs > 1<<20 || pl.ubatch > 1<<26 || len(arch) > 128 {
		return nil, fmt.Errorf("invalid layer count or context")
	}
	for _, key := range []string{"attention.head_count", "embedding_length", "attention.key_length", "attention.value_length", "attention.key_length_swa", "attention.value_length_swa", "attention.sliding_window", "attention.sliding_window_pattern", "attention.head_count_kv", "ssm.conv_kernel", "ssm.inner_size", "ssm.state_size", "ssm.group_count", "nextn_predict_layers"} {
		if x := metaInt(meta, arch+"."+key); x < 0 || x > 1<<26 {
			return nil, fmt.Errorf("invalid %s", key)
		}
	}
	layers := int(count)
	e.Layers = layers
	for il := 0; il < layers; il++ {
		if pl.onGPU(il, layers) {
			e.GPULayers++
		}
	}

	var total, cpu, hostCopy, lazy int64
	var hostCopyNames []string
	noGather := map[string]bool{}
	cpuByTensor := map[string]int64{}
	var tokenEmbd int64
	hasOutput := false
	for _, p := range parts {
		for _, t := range p.Tensors {
			if t.Size < 0 || t.Size > 1<<55-total {
				return nil, fmt.Errorf("invalid tensor size")
			}
			total += t.Size
			switch t.Name {
			case "token_embd.weight":
				tokenEmbd = t.Size
			case "output.weight":
				hasOutput = true
			}
			if pl.lazyTensor(t) {
				lazy += t.Size
				continue
			}
			if isInputTensor(t.Name) && !cudaGathers(t) {
				noGather[t.Name] = true
			}
			if pl.cpuTensor(t.Name, layers) {
				cpu += t.Size
				cpuByTensor[blkRe.ReplaceAllString(t.Name, "blk.N.")] += t.Size
			} else if isInputTensor(t.Name) && !cudaGathers(t) {
				hostCopy += t.Size
				hostCopyNames = append(hostCopyNames, strings.TrimSuffix(t.Name, ".weight"))
			}
		}
	}
	// Without output.weight llama.cpp ties the output to token_embd and loads
	// a second copy only when the two layers use different buffers.
	if !hasOutput && tokenEmbd > 0 && pl.cpuTensor("token_embd.weight", layers) != pl.cpuTensor("output.weight", layers) {
		total += tokenEmbd
		if pl.cpuTensor("output.weight", layers) {
			cpu += tokenEmbd
			cpuByTensor["output (tied to token_embd)"] += tokenEmbd
		}
	}
	names := make([]string, 0, len(cpuByTensor))
	for n := range cpuByTensor {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return cpuByTensor[names[i]] > cpuByTensor[names[j]] })
	for _, n := range names {
		e.CPUTensors = append(e.CPUTensors, fmt.Sprintf("%s (%.2f GiB)", n, float64(cpuByTensor[n])/gib))
	}

	heads := metaInt(meta, arch+".attention.head_count")
	embd := metaInt(meta, arch+".embedding_length")
	kLen := metaInt(meta, arch+".attention.key_length")
	vLen := metaInt(meta, arch+".attention.value_length")
	if heads > 0 && embd > 0 {
		if kLen == 0 {
			kLen = embd / heads
		}
		if vLen == 0 {
			vLen = embd / heads
		}
	}
	// head_count_kv is a scalar or one value per layer (0 for layers without
	// attention). The KV cache of a layer lives on that layer's device unless
	// -nkvo keeps it all on the CPU.
	kvHeads := layerInts(meta[arch+".attention.head_count_kv"], layers, heads)
	recurrent := recurrentLayers(meta, arch, layers)
	swa := layerInts(meta[arch+".attention.sliding_window_pattern"], layers, 0)
	if pattern := metaInt(meta, arch+".attention.sliding_window_pattern"); pattern > 0 {
		for i := range swa {
			if int64(i+1)%pattern == 0 {
				swa[i] = 0
			} else {
				swa[i] = 1
			}
		}
	}
	nSWA := metaInt(meta, arch+".attention.sliding_window")
	kLenSWA, vLenSWA := metaInt(meta, arch+".attention.key_length_swa"), metaInt(meta, arch+".attention.value_length_swa")
	if kLenSWA == 0 {
		kLenSWA, vLenSWA = kLen, vLen
	}
	// Mirrors llama_kv_cache_iswa: a sliding-window layer keeps n_swa tokens
	// per sequence plus one ubatch, padded to 256, never more than the context.
	swaTokens := int64(ctx)
	if nSWA > 0 && !pl.swaFull {
		swaTokens = min(int64(ctx), (nSWA*int64(pl.seqs)+int64(pl.ubatch)+255)/256*256)
	}
	var kvBytes, kvBytesCPU, fullBytesToken float64
	for il := range layers {
		if kvHeads[il] < 0 || kvHeads[il] > 1<<20 {
			return nil, fmt.Errorf("invalid KV head count")
		}
		if recurrent[il] || kvHeads[il] == 0 {
			continue
		}
		e.AttnLayers++
		perToken, tokens := float64(kvHeads[il]*(kLen+vLen))*bpe, int64(ctx)
		if swa[il] != 0 && nSWA > 0 {
			perToken, tokens = float64(kvHeads[il]*(kLenSWA+vLenSWA))*bpe, swaTokens
		} else {
			fullBytesToken += perToken
		}
		kvBytes += perToken * float64(tokens)
		if pl.kvCPU || !pl.onGPU(il, layers) {
			kvBytesCPU += perToken * float64(tokens)
		}
	}
	if kvBytes > 1<<60 || fullBytesToken > 1<<60 {
		return nil, fmt.Errorf("KV cache too large")
	}
	e.KVBytesToken = int64(fullBytesToken)
	e.TrainCtx = metaInt(meta, arch+".context_length")

	e.WeightsGiB = float64(total) / gib
	e.CPUGiB = float64(cpu) / gib
	e.GPUGiB = float64(total-cpu-lazy) / gib
	// Recurrent layers keep a fixed f32 state per sequence instead of a KV cache.
	stateBytes := recurrentStateBytes(meta, arch) * float64(pl.seqs)
	for il := range layers {
		if !recurrent[il] {
			continue
		}
		kvBytes += stateBytes
		if pl.kvCPU || !pl.onGPU(il, layers) {
			kvBytesCPU += stateBytes
		}
	}
	if kvBytes > 1<<60 {
		return nil, fmt.Errorf("recurrent cache too large")
	}
	e.KVGiB = kvBytes / gib
	e.KVCPUGiB = kvBytesCPU / gib
	e.MMProjGiB = float64(mmprojBytes) / gib
	mmGPU, mmCPU := e.MMProjGiB, 0.0
	if pl.mmprojCPU {
		mmGPU, mmCPU = 0, e.MMProjGiB
	}
	if e.GPUGiB > 0 || mmGPU > 0 {
		e.ComputeGiB = computeOverheadGiB
	}
	e.VRAMGiB = e.GPUGiB + (e.KVGiB - e.KVCPUGiB) + mmGPU + e.ComputeGiB
	if pl.specMTP {
		draftTokens := pl.specNMax
		if draftTokens == 0 {
			draftTokens = 3 // llama-server's default n_max
		}
		e.VRAMGiB += float64(mtpScratchMiB*draftTokens*pl.seqs) / 1024
		e.Reasons = append(e.Reasons, fmt.Sprintf("draft MTP reserves %d MiB per draft token and sequence for speculative buffers", mtpScratchMiB))
	}
	e.RAMGiB = e.KVCPUGiB + mmCPU + hostOverheadGiB
	e.LazyGiB = float64(lazy) / gib
	e.HostCopyGiB = float64(hostCopy) / gib
	if hostCopy > 0 {
		e.RAMGiB += float64(hostCopy) / gib
		e.Reasons = append(e.Reasons, fmt.Sprintf("%s: CUDA cannot read rows of this type, so a %.1f GiB copy also stays in RAM",
			strings.Join(hostCopyNames, ", "), float64(hostCopy)/gib))
	}
	if !pl.mapped {
		e.RAMGiB += e.CPUGiB
	}

	e.Fit = "ok"
	for _, c := range []struct {
		name       string
		use, limit float64
	}{{"VRAM", e.VRAMGiB, vramLimit}, {"RAM", e.RAMGiB, ramLimit}} {
		switch {
		case c.limit <= 0:
			e.Reasons = append(e.Reasons, fmt.Sprintf("%s size unknown: set modelManager.%sGiB", c.name, strings.ToLower(c.name)))
		case c.use > c.limit:
			e.Fit = "no"
			e.Reasons = append(e.Reasons, fmt.Sprintf("%s %.1f GiB is more than %.0f GiB", c.name, c.use, c.limit))
		case c.use > c.limit*0.92:
			if e.Fit == "ok" {
				e.Fit = "tight"
			}
			e.Reasons = append(e.Reasons, fmt.Sprintf("%s %.1f GiB is above 92 %% of %.0f GiB", c.name, c.use, c.limit))
		}
	}
	// Input-layer tables of 1 GiB or more can be worth moving with -ot.
	var inputCPU int64
	var inputNames []string
	for _, in := range inputTensors {
		if n := cpuByTensor[in+".weight"]; n >= 1<<30 && !noGather[in+".weight"] {
			inputCPU += n
			inputNames = append(inputNames, in)
		}
	}
	if inputCPU > 0 {
		e.Reasons = append(e.Reasons, fmt.Sprintf("%s stays on the CPU; -ot \"%s=CUDA0\" moves it to the GPU (VRAM %.1f GiB)",
			strings.Join(inputNames, ", "), strings.Join(inputNames, "|"), e.VRAMGiB+float64(inputCPU)/gib))
	}
	perRequestCtx := (int64(ctx) + int64(pl.seqs) - 1) / int64(pl.seqs)
	if e.TrainCtx > 0 && perRequestCtx > e.TrainCtx {
		e.Reasons = append(e.Reasons, fmt.Sprintf("context %d per request is larger than the training context (%d)", perRequestCtx, e.TrainCtx))
	}
	if layers == 0 || kLen == 0 {
		e.Reasons = append(e.Reasons, "incomplete attention metadata: KV cache not estimated")
	}
	return e, nil
}

// layerInts expands a scalar or per-layer metadata value to one int per layer.
func layerInts(v any, layers int, def int64) []int64 {
	out := make([]int64, layers)
	if arr, ok := v.([]int64); ok {
		copy(out, arr)
		return out
	}
	h := toInt64(v)
	if v == nil || h == 0 {
		h = def
	}
	for i := range out {
		out[i] = h
	}
	return out
}

// recurrentLayers mirrors the qwen3next/qwen35 loaders: an explicit
// recurrent_layers array, else every layer but each full_attention_interval-th
// one of the trunk; nextn (MTP) layers at the end keep full attention.
func recurrentLayers(meta map[string]any, arch string, layers int) []bool {
	out := make([]bool, layers)
	if arr, ok := meta[arch+".attention.recurrent_layers"].([]int64); ok {
		for i := range min(len(arr), layers) {
			out[i] = arr[i] != 0
		}
		return out
	}
	interval := metaInt(meta, arch+".full_attention_interval")
	if interval <= 0 {
		return out
	}
	trunk := layers - int(metaInt(meta, arch+".nextn_predict_layers"))
	for i := range trunk {
		out[i] = (int64(i)+1)%interval != 0
	}
	return out
}

// recurrentStateBytes is one sequence's conv + SSM state of a recurrent
// layer, f32 as llama.cpp allocates it.
func recurrentStateBytes(meta map[string]any, arch string) float64 {
	conv := metaInt(meta, arch+".ssm.conv_kernel")
	inner := metaInt(meta, arch+".ssm.inner_size")
	state := metaInt(meta, arch+".ssm.state_size")
	groups := metaInt(meta, arch+".ssm.group_count")
	if conv == 0 || inner == 0 {
		return 0
	}
	return (float64(conv-1)*(float64(inner)+2*float64(groups)*float64(state)) + float64(state)*float64(inner)) * 4
}

func isInputTensor(name string) bool {
	for _, in := range inputTensors {
		if name == in || strings.HasPrefix(name, in+".") {
			return true
		}
	}
	return false
}

// cudaGathers mirrors ggml-cuda's supports_op for GGML_OP_GET_ROWS on the
// types where it depends on the row: IQ4_NL and MXFP4 need rows that are a
// whole number of 256-value super-blocks. When it fails llama.cpp runs the
// gather on the CPU and keeps a host copy of the whole table, even when an
// -ot rule put the table in VRAM.
func cudaGathers(t ggufTensor) bool {
	const iq4NL, mxfp4 = 20, 39
	if t.Type == iq4NL || t.Type == mxfp4 {
		return t.Ne0%256 == 0
	}
	return true
}
