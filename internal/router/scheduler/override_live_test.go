package scheduler

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

// Every viable request with force/context overrides and runtime policy changes is
// served, on the requested GPU and context, without stopping active work.
func TestZOverrideLive(t *testing.T) {
	cases := []struct {
		seed int64
		ops  int
	}{
		{seed: 775, ops: 3},
		{seed: 384, ops: 4},
		{seed: 93, ops: 5},
		{seed: 121, ops: 5},
		{seed: 236, ops: 5},
		{seed: 56, ops: 8},
		{seed: 1590, ops: 3},
		{seed: 2177, ops: 3},
		{seed: 2248, ops: 3},
		{seed: 3052, ops: 3},
		{seed: 763, ops: 4},
		{seed: 770, ops: 4},
		{seed: 850, ops: 4},
		{seed: 111, ops: 5},
		{seed: 0, ops: 40},
	}
	bad := 0
	for _, testCase := range cases {
		seed, ops := testCase.seed, testCase.ops
		rng := rand.New(rand.NewSource(seed))
		ng := 2 + rng.Intn(2)
		s, f, clk := elasticFixture(t, ng, 1+rng.Intn(2), rng.Intn(2))
		s.placement.cfg.MaxQueuedRequestsPerModel = 100
		m := s.placement.cfg.Models["m"]
		m.MaxReplicas = 1 + rng.Intn(2)
		m.ReplicaMinSavings = 0
		s.placement.cfg.Models["m"] = m
		base := m.Request.Signature.Context
		f.stopConfirms = true
		f.onStop = func(ids []string) {
			for _, id := range ids {
				if s.inFlight[id] != 0 {
					t.Errorf("seed %d stopped active %s", seed, id)
				}
			}
		}
		type want struct {
			gpu    string
			ctx    int
			strict bool
		}
		wants := map[string]want{}
		seen := 0
		log := ""
		check := func() {
			for ; seen < len(f.grants); seen++ {
				g := f.grants[seen]
				w := wants[g.req.RequestID]
				if g.err != nil {
					bad++
					t.Errorf("seed %d %s error %v want %+v\n%s", seed, g.req.RequestID, g.err, w, log)
					continue
				}
				r := s.placement.residents[g.model]
				if r == nil {
					t.Errorf("seed %d %s served by unknown %s", seed, g.req.RequestID, g.model)
					continue
				}
				if r.signature.Context != w.ctx {
					bad++
					t.Errorf("seed %d %s served ctx %d want %d\n%s", seed, g.req.RequestID, r.signature.Context, w.ctx, log)
				}
				if w.strict {
					for i, b := range r.vector {
						if b > 0 && s.placement.gpuOrder[i] != w.gpu {
							bad++
							t.Errorf("seed %d %s served on %s want %s\n%s", seed, g.req.RequestID, s.placement.gpuOrder[i], w.gpu, log)
						}
					}
				}
			}
			snap, _ := s.placementSnapshot()
			_, av := placementResources(snap)
			for _, b := range av {
				if b < 0 {
					bad++
					t.Errorf("seed %d over budget", seed)
				}
			}
			n := map[string]int{}
			for _, in := range snap.Instances {
				n[in.LogicalID]++
			}
			if n["m"] > m.MaxReplicas || n["other"] > 1 || n["small"] > 1 {
				bad++
				t.Errorf("seed %d copies %v max %d\n%s", seed, n, m.MaxReplicas, log)
			}
		}
		finish := func() {
			*clk = clk.Add(time.Second)
			for i := range f.gpus {
				f.gpus[i].Utilization.SampledAt = *clk
			}
			for _, k := range []string{"m", ReplicaKey("m"), "other", "small"} {
				if s.active[k] != nil && rng.Intn(2) == 0 {
					f.setState(k, process.StateReady)
					log += "ready " + k + "; "
					s.OnSwapDone(f.done(k, nil))
					check()
				}
				if s.inFlight[k] > 0 && rng.Intn(2) == 0 {
					log += "end " + k + "; "
					s.OnServeDone(ServeDoneEvent{ModelID: k})
					check()
				}
			}
			s.OnPlacementTimer()
			check()
		}
		for i := 0; i < ops; i++ {
			if rng.Intn(2) == 0 {
				name := []string{"m", "m", "other", "small"}[rng.Intn(4)]
				id := fmt.Sprintf("r%d-%s", i, name)
				q := idReq(name, id)
				w := want{ctx: s.placement.cfg.Models[name].Request.Signature.Context}
				if rng.Intn(2) == 0 {
					w.strict, w.gpu = true, fmt.Sprintf("gpu-%d", rng.Intn(ng))
					q.PlacementMode, q.GPUUUIDs = "force", []string{w.gpu}
				} else if rng.Intn(3) == 0 {
					q.PlacementMode, q.GPUUUIDs = "prefer", []string{fmt.Sprintf("gpu-%d", rng.Intn(ng))}
				}
				if name == "m" && rng.Intn(3) == 0 {
					w.ctx = base + 4096*(1+rng.Intn(2))
					q.ContextTokens = w.ctx
				}
				wants[id] = w
				log += fmt.Sprintf("%s:%s%v c%d; ", id, q.PlacementMode, q.GPUUUIDs, q.ContextTokens)
				s.OnRequest(q)
				check()
			}
			if rng.Intn(10) == 0 {
				p := s.placement.cfg.Models["m"]
				p.Policy = PlacementPolicy{Mode: "auto"}
				if rng.Intn(2) == 0 {
					p.Policy = PlacementPolicy{Mode: "force", GPUs: []string{fmt.Sprintf("gpu-%d", rng.Intn(ng))}}
				}
				s.placement.cfg.Models["m"] = p
				log += fmt.Sprintf("POL %v; ", p.Policy)
			}
			finish()
		}
		for i := 0; i < 600 && (len(s.queued) > 0 || len(s.active) > 0); i++ {
			finish()
		}
		if len(f.grants) != len(wants) || len(s.queued) > 0 || len(s.placement.contextTransitions) > 0 || s.placement.claim != nil {
			bad++
			q := ""
			for _, r := range s.queued {
				q += fmt.Sprintf("%s %s%v c%d; ", r.RequestID, r.PlacementMode, r.GPUUUIDs, r.ContextTokens)
			}
			res := ""
			for k, r := range s.placement.residents {
				res += fmt.Sprintf("%s v%v c%d tr%v dr%v if%d; ", k, r.vector, r.signature.Context, r.transitioning, r.draining, s.inFlight[k])
			}
			t.Errorf("seed %d gpus %d max %d thr %d: sent %d answered %d\nqueued %s\nres %s\npol %v claim %v trans %d\n", seed, ng, m.MaxReplicas, m.ReplicaQueueThreshold, len(wants), len(f.grants), q, res, s.placement.cfg.Models["m"].Policy, s.placement.claim, len(s.placement.contextTransitions))
		}
	}
	if bad > 0 {
		t.Logf("override probe recorded %d invariant failures", bad)
	}
}

func TestZSplitOnlyForceRejected(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	m := s.placement.cfg.Models["m"]
	m.Request.Single, m.Request.Split = 0, []int64{5 * placementGiB, 5 * placementGiB}
	s.placement.cfg.Models["m"] = m
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-0"))
	if len(f.starts) != 1 || len(f.stops) != 0 || f.grants[len(f.grants)-1].err == nil {
		t.Fatalf("starts %d stops %d grants %+v", len(f.starts), len(f.stops), f.grants)
	}
}
