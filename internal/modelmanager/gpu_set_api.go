package modelmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

type gpuSetConvertRequest struct {
	ID        string            `json:"id"`
	Mode      string            `json:"mode"` // auto | fixed
	GPUPools  map[string]string `json:"gpuPools"`
	Stage     string            `json:"stage"` // preview | apply
	ConfigSHA string            `json:"configSha"`
	PlanSHA   string            `json:"planSha"`
}

func (m *Manager) handleGPUSetConvert(w http.ResponseWriter, r *http.Request, actor string, cfg config.Config) {
	var req gpuSetConvertRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if req.ID == "" || (req.Mode != "auto" && req.Mode != "fixed") || (req.Stage != "preview" && req.Stage != "apply") {
		writeErr(w, 400, errors.New("id, mode, and stage (preview or apply) are required"))
		return
	}
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	var next []byte
	if req.Mode == "auto" {
		model, ok := cfg.Models[req.ID]
		if !ok {
			writeErr(w, 400, fmt.Errorf("model %q does not exist", req.ID))
			return
		}
		if _, exists := cfg.Selectors[req.ID]; exists {
			writeErr(w, 400, fmt.Errorf("%q is already a selector", req.ID))
			return
		}
		path, projector, ctx, kv := launchArgs(model.Cmd)
		if !strings.HasSuffix(strings.ToLower(path), ".gguf") {
			writeErr(w, 400, errors.New("automatic GPU conversion requires a registered local GGUF model"))
			return
		}
		if ctx == 0 {
			parts, _, e := localHeaders(path)
			if e != nil {
				writeErr(w, 400, e)
				return
			}
			ctx = int(metaInt(parts[0].Meta, parts[0].Arch+".context_length"))
		}
		var projectorBytes int64
		if projector != "" {
			if fi, e := os.Stat(projector); e == nil {
				projectorBytes = fi.Size()
			}
		}
		copies, e := m.planGPUModels(cfg, RegisterRequest{Name: req.ID, GPU: "auto", GPUPools: req.GPUPools}, path, ctx, kv, projectorBytes, model.Cmd)
		if e != nil {
			writeErr(w, 400, e)
			return
		}
		next, err = convertModelToGPUSet(raw, cfg, req.ID, copies)
	} else {
		next, err = convertGPUSetToFixed(raw, cfg, req.ID)
	}
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	wanted, err := m.loadCandidate(m.configPath, next)
	if err != nil {
		writeErr(w, 400, fmt.Errorf("converted configuration failed validation: %w", err))
		return
	}
	configSHA := sha(raw)
	planSHA := gpuSetConversionSHA(raw, next, req.ID, req.Mode, req.GPUPools)
	if req.Stage == "preview" {
		writeJSON(w, http.StatusOK, map[string]string{"diff": configDiff(raw, next), "configSha": configSHA, "planSha": planSHA})
		return
	}
	if req.ConfigSHA != configSHA || req.PlanSHA != planSHA {
		writeErr(w, http.StatusConflict, staleEdit)
		return
	}
	t, err := m.queue.add("edit", "convert GPU set: "+req.ID, actor, func(ctx context.Context, t *Task) (any, error) {
		if err := m.waitIdle(ctx, t); err != nil {
			return nil, err
		}
		backup, err := m.changeConfig(actor, configChange{ctx: ctx, task: t, action: "gpu-set-convert", detail: map[string]any{"model": req.ID, "mode": req.Mode},
			edit: func(current []byte) ([]byte, error) {
				if sha(current) != sha(raw) {
					return nil, staleEdit
				}
				return next, ctx.Err()
			},
			check: func(current config.Config) error {
				if !reflect.DeepEqual(current.Models, wanted.Models) || !reflect.DeepEqual(current.Selectors, wanted.Selectors) || !reflect.DeepEqual(current.Routing, wanted.Routing) {
					return staleEdit
				}
				return ctx.Err()
			},
			done: func(current config.Config) bool {
				return reflect.DeepEqual(current.Models, wanted.Models) && reflect.DeepEqual(current.Selectors, wanted.Selectors) && reflect.DeepEqual(current.Routing, wanted.Routing)
			}})
		return map[string]string{"backup": backup}, err
	})
	if err != nil {
		writeQueueErr(w, t, err)
		return
	}
	writeJSON(w, http.StatusAccepted, t)
}

func gpuSetConversionSHA(raw, next []byte, id, mode string, pools map[string]string) string {
	binding, _ := json.Marshal(struct {
		ID    string            `json:"id"`
		Mode  string            `json:"mode"`
		Pools map[string]string `json:"pools"`
	}{id, mode, pools})
	return sha([]byte(sha(raw) + sha(next) + string(binding)))
}

// configDiff returns a compact unified-style hunk around changed YAML lines.
func configDiff(before, after []byte) string {
	a := strings.Split(strings.TrimSuffix(string(before), "\n"), "\n")
	b := strings.Split(strings.TrimSuffix(string(after), "\n"), "\n")
	ops := compactLineDiff(a, b)
	var out strings.Builder
	out.WriteString("--- current\n+++ proposed\n")
	for _, hunk := range diffHunks(ops, 3) {
		oldStart, newStart := diffLineNumbers(ops, hunk[0])
		oldCount, newCount := 0, 0
		for _, op := range ops[hunk[0]:hunk[1]] {
			if op.kind != '+' {
				oldCount++
			}
			if op.kind != '-' {
				newCount++
			}
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for _, op := range ops[hunk[0]:hunk[1]] {
			out.WriteByte(op.kind)
			out.WriteString(op.line)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

type lineDiffOp struct {
	kind byte
	line string
}
type lineMatch struct{ a, b int }

func compactLineDiff(a, b []string) []lineDiffOp {
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	left, right := a[prefix:len(a)-suffix], b[prefix:len(b)-suffix]
	ops := make([]lineDiffOp, 0, len(a)+len(b))
	for _, line := range a[:prefix] {
		ops = append(ops, lineDiffOp{' ', line})
	}
	if len(left) > 0 && len(right) > 0 && len(left) <= 8_000_000/(len(right)+1) {
		ops = append(ops, lcsLineDiff(left, right)...)
	} else {
		ops = append(ops, patienceLineDiff(left, right)...)
	}
	for i := suffix; i > 0; i-- {
		ops = append(ops, lineDiffOp{' ', a[len(a)-i]})
	}
	return ops
}

func lcsLineDiff(a, b []string) []lineDiffOp {
	width := len(b) + 1
	dp := make([]uint32, (len(a)+1)*width)
	for i := len(a) - 1; i >= 0; i-- {
		row, next := i*width, (i+1)*width
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[row+j] = dp[next+j+1] + 1
			} else if dp[next+j] >= dp[row+j+1] {
				dp[row+j] = dp[next+j]
			} else {
				dp[row+j] = dp[row+j+1]
			}
		}
	}
	ops := make([]lineDiffOp, 0, len(a)+len(b))
	for i, j := 0, 0; i < len(a) || j < len(b); {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			ops = append(ops, lineDiffOp{' ', a[i]})
			i++
			j++
		case i < len(a) && (j == len(b) || dp[(i+1)*width+j] >= dp[i*width+j+1]):
			ops = append(ops, lineDiffOp{'-', a[i]})
			i++
		default:
			ops = append(ops, lineDiffOp{'+', b[j]})
			j++
		}
	}
	return ops
}

func patienceLineDiff(a, b []string) []lineDiffOp {
	type occurrence struct{ index, count int }
	left, right := map[string]occurrence{}, map[string]occurrence{}
	for i, line := range a {
		v := left[line]
		v.index, v.count = i, v.count+1
		left[line] = v
	}
	for i, line := range b {
		v := right[line]
		v.index, v.count = i, v.count+1
		right[line] = v
	}
	var candidates []lineMatch
	for line, x := range left {
		if y, ok := right[line]; ok && x.count == 1 && y.count == 1 {
			candidates = append(candidates, lineMatch{x.index, y.index})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].a < candidates[j].a })
	tails, tailIndexes, previous := []int{}, []int{}, make([]int, len(candidates))
	for i, pair := range candidates {
		k := sort.Search(len(tails), func(k int) bool { return tails[k] >= pair.b })
		prior := -1
		if k > 0 {
			prior = tailIndexes[k-1]
		}
		if k == len(tails) {
			tails = append(tails, pair.b)
			tailIndexes = append(tailIndexes, i)
		} else {
			tails[k], tailIndexes[k] = pair.b, i
		}
		previous[i] = prior
	}
	var anchors []lineMatch
	if len(tailIndexes) > 0 {
		for i := tailIndexes[len(tailIndexes)-1]; i >= 0; i = previous[i] {
			anchors = append(anchors, candidates[i])
			if previous[i] < 0 {
				break
			}
		}
		for i, j := 0, len(anchors)-1; i < j; i, j = i+1, j-1 {
			anchors[i], anchors[j] = anchors[j], anchors[i]
		}
	}
	ops := make([]lineDiffOp, 0, len(a)+len(b))
	pa, pb := 0, 0
	for _, anchor := range append(anchors, lineMatch{len(a), len(b)}) {
		for ; pa < anchor.a; pa++ {
			ops = append(ops, lineDiffOp{'-', a[pa]})
		}
		for ; pb < anchor.b; pb++ {
			ops = append(ops, lineDiffOp{'+', b[pb]})
		}
		if anchor.a < len(a) {
			ops = append(ops, lineDiffOp{' ', a[pa]})
			pa++
			pb++
		}
	}
	return ops
}

func diffHunks(ops []lineDiffOp, context int) [][2]int {
	var changes [][2]int
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := i
		for i < len(ops) && ops[i].kind != ' ' {
			i++
		}
		changes = append(changes, [2]int{start, i})
	}
	var hunks [][2]int
	for _, change := range changes {
		start, end := change[0]-context, change[1]+context
		if start < 0 {
			start = 0
		}
		if end > len(ops) {
			end = len(ops)
		}
		if len(hunks) > 0 && start <= hunks[len(hunks)-1][1] {
			if end > hunks[len(hunks)-1][1] {
				hunks[len(hunks)-1][1] = end
			}
		} else {
			hunks = append(hunks, [2]int{start, end})
		}
	}
	return hunks
}

func diffLineNumbers(ops []lineDiffOp, at int) (int, int) {
	oldLine, newLine := 1, 1
	for _, op := range ops[:at] {
		if op.kind != '+' {
			oldLine++
		}
		if op.kind != '-' {
			newLine++
		}
	}
	return oldLine, newLine
}
