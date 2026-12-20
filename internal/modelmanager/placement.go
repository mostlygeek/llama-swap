package modelmanager

// Tensor placement as llama.cpp decides it from a llama-server command line.
// Rules follow src/llama-model.cpp and common/arg.cpp of llama.cpp.

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// Tensors of llama.cpp's input layer (LLM_TENSOR_LAYER_INPUT in
// src/llama-arch.cpp). llama.cpp always keeps them on the CPU unless an
// --override-tensor rule matches them.
var inputTensors = []string{"token_embd", "position_embd", "token_types", "value_embd", "per_layer_token_embd", "masked_embd_centroids", "masked_embd_ordering", "mask_embd"}

// llama.cpp's LLM_FFN_EXPS_REGEX, used by --cpu-moe and --n-cpu-moe.
const ffnExpsRegex = `\.ffn_(up|down|gate|gate_up)_(ch|)exps`

var blkRe = regexp.MustCompile(`^blk\.(\d+)\.`)

type override struct {
	limit int
	re    *regexp.Regexp
	cpu   bool
}

// placement is what a llama-server command line says about where weights,
// KV cache and projector live.
type placement struct {
	cpuOnly   bool
	ngl       int // -1 auto (llama.cpp default), -2 all, else a layer count
	overrides []override
	kvCPU     bool
	mmprojCPU bool
	mapped    bool // weights left on the CPU stay memory-mapped
	seqs      int  // -np, 4 when unset; sliding-window caches and recurrent state are per sequence
	ubatch    int
	swaFull   bool
	lazyMode  string // --lazy-mode: auto (default), on, off
	specMTP   bool
	specNMax  int
	flags     []string
	notes     []string
}

func parsePlacement(cmd string) placement {
	p := placement{ngl: -1, mapped: true, seqs: 4, ubatch: 512, lazyMode: "auto"}
	args, err := config.SanitizeCommand(cmd)
	if err != nil {
		p.notes = append(p.notes, "template command could not be parsed: "+err.Error())
		return p
	}
	projectorSet := false
	addOverride := func(pattern string, cpu bool) {
		re, err := regexp.Compile(pattern)
		if err != nil {
			p.notes = append(p.notes, fmt.Sprintf("-ot %q ignored by the estimate", pattern))
			return
		}
		p.overrides = append(p.overrides, override{re: re, cpu: cpu})
	}
	for i := 0; i < len(args); i++ {
		flag, value, hasValue := args[i], "", false
		if strings.HasPrefix(flag, "--") {
			if k, v, ok := strings.Cut(flag, "="); ok {
				flag, value, hasValue = k, v, true
			}
			// llama.cpp reads --gpu_layers as --gpu-layers.
			flag = strings.ReplaceAll(flag, "_", "-")
		}
		next := func() string {
			if hasValue {
				return value
			}
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch flag {
		case "-dev", "--device":
			p.cpuOnly = next() == "none"
		case "-ngl", "--gpu-layers", "--n-gpu-layers":
			v := next()
			p.flags = append(p.flags, "-ngl "+v)
			switch v {
			case "auto":
				p.ngl = -1
			case "all":
				p.ngl = -2
			default:
				if n, err := strconv.Atoi(v); err == nil {
					p.ngl = n
				}
			}
		case "-ot", "--override-tensor":
			v := next()
			p.flags = append(p.flags, "-ot "+v)
			for _, rule := range strings.Split(v, ",") {
				pat, buft, ok := strings.Cut(rule, "=")
				if !ok {
					continue
				}
				addOverride(pat, strings.EqualFold(buft, "CPU"))
			}
		case "-cmoe", "--cpu-moe":
			p.flags = append(p.flags, flag)
			addOverride(ffnExpsRegex, true)
		case "-ncmoe", "--n-cpu-moe":
			v := next()
			p.flags = append(p.flags, flag+" "+v)
			n, _ := strconv.Atoi(v)
			if n > 0 {
				p.overrides = append(p.overrides, override{re: regexp.MustCompile(ffnExpsRegex), cpu: true, limit: n})
			}
		case "-nkvo", "--no-kv-offload", "-kvo", "--kv-offload":
			p.flags = append(p.flags, flag)
			p.kvCPU = flag == "-nkvo" || flag == "--no-kv-offload"
		case "-mmdev", "--mmproj-device":
			v := next()
			p.flags = append(p.flags, flag+" "+v)
			// llama.cpp applies projector flags in order; "none" keeps it off the GPU.
			p.mmprojCPU = strings.EqualFold(v, "cpu") || strings.EqualFold(v, "none")
			projectorSet = true
		case "--no-mmproj-offload":
			p.flags = append(p.flags, flag)
			p.mmprojCPU, projectorSet = true, true
		case "--no-mmap", "--mlock", "-dio", "--direct-io", "-ndio", "--no-direct-io":
			p.flags = append(p.flags, flag)
			p.mapped = false
		case "--mmap":
			p.flags = append(p.flags, flag)
			p.mapped = true
		case "-lm", "--load-mode":
			v := next()
			p.flags = append(p.flags, "--load-mode "+v)
			p.mapped = v == "auto" || v == "mmap"
		case "-np", "--parallel":
			if n, err := strconv.Atoi(next()); err == nil && n > 0 {
				p.seqs = n
			}
		case "-ub", "--ubatch-size":
			if n, err := strconv.Atoi(next()); err == nil && n > 0 {
				p.ubatch = n
			}
		case "--swa-full":
			p.flags = append(p.flags, flag)
			p.swaFull = true
		case "-lzm", "--lazy-mode":
			p.lazyMode = next()
			p.flags = append(p.flags, "--lazy-mode "+p.lazyMode)
		case "--spec-type":
			for _, spec := range strings.Split(next(), ",") {
				if strings.TrimSpace(spec) == "draft-mtp" {
					p.specMTP = true
				}
			}
		case "--spec-draft-n-max":
			if n, err := strconv.Atoi(next()); err == nil && n >= 0 && n <= 1024 {
				p.specNMax = n
			}
		}
	}
	if p.cpuOnly {
		p.ngl = 0
		p.mmprojCPU = p.mmprojCPU || !projectorSet
		p.flags = append(p.flags, "--device none")
	}
	if p.ngl == -1 {
		p.notes = append(p.notes, "-ngl is auto: estimated with every layer on the GPU")
	}
	return p
}

// onGPU mirrors get_layer_buft_list in src/llama-model.cpp: the last ngl
// layers, counting the output layer as layer nLayer, go to the GPU.
func (p placement) onGPU(il, nLayer int) bool {
	if p.ngl < 0 {
		return true
	}
	start := max(nLayer+1-p.ngl, 0)
	return il >= start && il-start < min(p.ngl, nLayer+1)
}

// lazyTensor reports whether llama.cpp reads the tensor's rows from disk on
// demand instead of loading it (TENSOR_READ_LAZY in src/models/*.cpp, the
// size rule in llama_model_loader::lazy_read::add).
func (p placement) lazyTensor(t ggufTensor) bool {
	if t.Name != "per_layer_token_embd.weight" {
		return false
	}
	switch p.lazyMode {
	case "on":
		return true
	case "off":
		return false
	}
	return t.Size > 4<<30
}

// cpuTensor reports whether llama.cpp loads the tensor into a CPU buffer:
// the first matching override wins, then the input layer, then -ngl.
func (p placement) cpuTensor(name string, nLayer int) bool {
	for _, o := range p.overrides {
		if o.limit > 0 {
			m := blkRe.FindStringSubmatch(name)
			if m == nil {
				continue
			}
			layer, err := strconv.Atoi(m[1])
			if err != nil || layer >= o.limit {
				continue
			}
		}
		if o.re.MatchString(name) {
			return o.cpu
		}
	}
	if isInputTensor(name) {
		return true
	}
	if m := blkRe.FindStringSubmatch(name); m != nil {
		il, _ := strconv.Atoi(m[1])
		return !p.onGPU(il, nLayer)
	}
	return !p.onGPU(nLayer, nLayer)
}
