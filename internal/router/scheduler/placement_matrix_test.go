package scheduler

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
)

const matrixFixturePath = "testdata/fulcro_config_v4.json"

type matrixGPU struct {
	capacity int64
	external int64
	active   bool
	load     float64
}

type matrixInstance struct {
	key       string
	logical   string
	g0        int64
	g1        int64
	state     InstanceState
	active    int
	protected bool
	committed bool
	age       int
}

type matrixReservation struct {
	key string
	g0  int64
	g1  int64
}

type matrixRequest struct {
	logical string
	single  int64
	split0  int64
	split1  int64
}

type matrixCase struct {
	id          string
	gpus        [2]matrixGPU
	insts       []matrixInstance
	res         []matrixReservation
	req         matrixRequest
	wantVictims []string
}

func mIdle(key, logical string, g0, g1 int64, age int) matrixInstance {
	return matrixInstance{key: key, logical: logical, g0: g0, g1: g1, state: InstanceReady, age: age}
}

func mBusy(key, logical string, g0, g1 int64) matrixInstance {
	return matrixInstance{key: key, logical: logical, g0: g0, g1: g1, state: InstanceReady, active: 1, age: 5}
}

func mBusyAge(key, logical string, g0, g1 int64, age int) matrixInstance {
	inst := mBusy(key, logical, g0, g1)
	inst.age = age
	return inst
}

func mProtected(key, logical string, g0, g1 int64) matrixInstance {
	return matrixInstance{key: key, logical: logical, g0: g0, g1: g1, state: InstanceReady, protected: true, age: 5}
}

func mProtectedAge(key, logical string, g0, g1 int64, age int) matrixInstance {
	inst := mProtected(key, logical, g0, g1)
	inst.age = age
	return inst
}

func mLoading(key, logical string, g0, g1 int64) matrixInstance {
	return matrixInstance{key: key, logical: logical, g0: g0, g1: g1, state: InstanceLoading, age: 5}
}

func mSaturated(key, logical string, g0, g1 int64) matrixInstance {
	return matrixInstance{key: key, logical: logical, g0: g0, g1: g1, state: InstanceSaturated, active: 2, age: 5}
}

func mRes(key string, g0, g1 int64) matrixReservation {
	return matrixReservation{key: key, g0: g0, g1: g1}
}

func mReq(single int64, split [2]int64) matrixRequest {
	return matrixRequest{single: single, split0: split[0], split1: split[1]}
}

func matrixBuild(tc matrixCase) (Snapshot, Request) {
	gpus := make([]GPU, 2)
	for i := range gpus {
		capacity := tc.gpus[i].capacity
		if capacity == 0 {
			capacity = 24
		}
		gpus[i] = GPU{
			UUID:        fmt.Sprintf("gpu-%d", i),
			Rank:        i,
			Capacity:    capacity * placementGiB,
			Margin:      placementGiB,
			External:    tc.gpus[i].external * placementGiB,
			Active:      tc.gpus[i].active,
			Utilization: placementFresh(tc.gpus[i].load),
		}
	}

	var instances []Instance
	for _, spec := range tc.insts {
		state := spec.state
		if state == "" {
			state = InstanceReady
		}
		instances = append(instances, Instance{
			Key:        spec.key,
			LogicalID:  spec.logical,
			Signature:  placementSignature(),
			State:      state,
			Vector:     []int64{spec.g0 * placementGiB, spec.g1 * placementGiB},
			Active:     spec.active,
			Protected:  spec.protected,
			Committed:  spec.committed,
			LastActive: placementAgo(spec.age),
		})
	}

	var reservations []Reservation
	for _, spec := range tc.res {
		reservations = append(reservations, Reservation{
			Key:    spec.key,
			Vector: []int64{spec.g0 * placementGiB, spec.g1 * placementGiB},
		})
	}

	logical := tc.req.logical
	if logical == "" {
		logical = "m"
	}
	var split []int64
	if tc.req.split0 > 0 && tc.req.split1 > 0 {
		split = []int64{tc.req.split0 * placementGiB, tc.req.split1 * placementGiB}
	}
	request := Request{
		LogicalID: logical,
		Signature: placementSignature(),
		Single:    tc.req.single * placementGiB,
		Split:     split,
	}
	return Snapshot{GPUs: gpus, Instances: instances, Reservations: reservations}, request
}

func matrixOutputs(decision Decision) map[string]int {
	out := map[string]int{
		"aR": 0, "aW": 0, "aG0": 0, "aG1": 0, "aE0": 0, "aE1": 0, "aX": 0,
	}
	switch decision.Action {
	case ActionReuse:
		out["aR"] = 1
	case ActionWait:
		out["aW"] = 1
	case ActionReject:
		out["aX"] = 1
	case ActionLoad:
		for _, uuid := range decision.GPUs {
			switch uuid {
			case "gpu-0":
				out["aG0"] = 1
			case "gpu-1":
				out["aG1"] = 1
			}
		}
		for _, deficit := range decision.Deficit {
			switch deficit.GPU {
			case "gpu-0":
				out["aE0"] = 1
			case "gpu-1":
				out["aE1"] = 1
			}
		}
	}
	return out
}

type matrixFixture struct {
	Cases []struct {
		ID      string         `json:"id"`
		Outputs map[string]int `json:"outputs"`
	} `json:"cases"`
}

type matrixObserved struct {
	id      string
	outputs map[string]int
}

func matrixExport(path string, results []matrixObserved) error {
	type exported struct {
		ID      string         `json:"id"`
		Outputs map[string]int `json:"outputs"`
	}
	rows := make([]exported, 0, len(results))
	for _, result := range results {
		rows = append(rows, exported{ID: result.id, Outputs: result.outputs})
	}
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

var matrixCases = []matrixCase{
	{id: "case-1", req: mReq(20, [2]int64{})},
	{id: "case-2", insts: []matrixInstance{mBusy("busy1", "busy1", 0, 20)}, req: mReq(20, [2]int64{})},
	{id: "case-3", insts: []matrixInstance{mBusy("busy0", "busy0", 20, 0)}, req: mReq(20, [2]int64{})},
	{id: "case-4", insts: []matrixInstance{mIdle("ready", "m", 20, 0, 5)}, req: mReq(20, [2]int64{})},
	{id: "case-5", insts: []matrixInstance{mLoading("loading", "m", 20, 0)}, req: mReq(20, [2]int64{})},
	{
		id:          "case-6",
		insts:       []matrixInstance{mIdle("v0", "old", 20, 0, 30), mBusy("busy1", "busy1", 0, 20)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"v0"},
	},
	{
		id:          "case-7",
		insts:       []matrixInstance{mBusy("busy0", "busy0", 20, 0), mIdle("v1", "old", 0, 20, 30)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"v1"},
	},
	{
		id:          "case-8",
		insts:       []matrixInstance{mIdle("v0g0", "old0", 20, 0, 40), mIdle("v1g1", "old1", 0, 20, 10)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"v0g0"},
	},
	{id: "case-9", insts: []matrixInstance{mIdle("evict0", "old", 20, 0, 30)}, req: mReq(20, [2]int64{})},
	{id: "case-10", insts: []matrixInstance{mBusy("a0", "active0", 20, 0), mBusy("a1", "active1", 0, 20)}, req: mReq(20, [2]int64{})},
	{id: "case-11", req: mReq(0, [2]int64{12, 12})},
	{
		id:          "case-12",
		insts:       []matrixInstance{mIdle("v0", "old0", 20, 0, 20), mIdle("v1", "old1", 0, 20, 10)},
		req:         mReq(0, [2]int64{20, 20}),
		wantVictims: []string{"v0", "v1"},
	},
	{
		id:          "case-13",
		insts:       []matrixInstance{mIdle("v0", "old0", 20, 0, 20)},
		req:         mReq(0, [2]int64{20, 10}),
		wantVictims: []string{"v0"},
	},
	{
		id:          "case-14",
		insts:       []matrixInstance{mIdle("v1", "old1", 0, 20, 20)},
		req:         mReq(0, [2]int64{10, 20}),
		wantVictims: []string{"v1"},
	},
	{id: "case-15", insts: []matrixInstance{mBusy("busy0", "busy0", 10, 0)}, req: mReq(20, [2]int64{12, 12})},
	{
		id:          "case-16",
		insts:       []matrixInstance{mIdle("v0", "old0", 12, 0, 30), mProtected("v1", "prot1", 0, 12)},
		req:         mReq(20, [2]int64{10, 10}),
		wantVictims: []string{"v0"},
	},
	{id: "case-17", req: mReq(30, [2]int64{})},
	{id: "case-18", insts: []matrixInstance{mBusy("orch", "orchestrator", 20, 0)}, req: matrixRequest{logical: "worker", single: 20}},
	{
		id:          "case-19",
		insts:       []matrixInstance{mIdle("v0", "old0", 20, 0, 10), mIdle("v1", "old1", 0, 20, 40)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"v1"},
	},
	{
		id:          "case-20",
		insts:       []matrixInstance{mIdle("v0", "old0", 20, 0, 20), mIdle("v1", "old1", 0, 20, 20)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"v0"},
	},
	{
		id:          "case-21",
		insts:       []matrixInstance{mBusyAge("oldbusy", "old0", 20, 0, 60), mIdle("v1", "old1", 0, 20, 30)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"v1"},
	},
	{
		id:          "case-22",
		insts:       []matrixInstance{mProtectedAge("oldprot", "old0", 20, 0, 60), mIdle("v1", "old1", 0, 20, 30)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"v1"},
	},
	{
		id:          "case-23",
		insts:       []matrixInstance{mIdle("a", "old-a", 10, 0, 60), mIdle("b", "old-b", 10, 0, 30), mBusy("busy1", "busy", 0, 20)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"a", "b"},
	},
	{
		id:          "case-24",
		insts:       []matrixInstance{mBusy("busy", "busy", 15, 0), mIdle("old", "old-a", 5, 0, 90), mIdle("c", "old-c", 0, 20, 15)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"c"},
	},
	{
		id:          "case-25",
		insts:       []matrixInstance{mIdle("old", "old-a", 10, 0, 60), mIdle("recent", "recent-a", 10, 0, 5), mIdle("mid", "mid-b", 0, 20, 20)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"mid"},
	},
	{
		id:          "case-26",
		insts:       []matrixInstance{mIdle("dual", "old-dual", 12, 12, 20), mProtected("blocker", "protected-1", 0, 5)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"dual"},
	},
	{
		id:          "case-27",
		insts:       []matrixInstance{mIdle("v0", "old0", 12, 0, 30), mProtected("v1", "prot1", 0, 12)},
		req:         mReq(20, [2]int64{10, 10}),
		wantVictims: []string{"v0"},
	},
	{
		id:          "case-28",
		insts:       []matrixInstance{mIdle("v0", "old0", 12, 0, 10), mIdle("v1", "old1", 0, 12, 40)},
		req:         mReq(20, [2]int64{10, 10}),
		wantVictims: []string{"v1"},
	},
	{
		id:          "case-29",
		insts:       []matrixInstance{mIdle("v0", "old0", 12, 0, 40), mIdle("v1", "old1", 0, 12, 10)},
		req:         mReq(20, [2]int64{10, 10}),
		wantVictims: []string{"v0"},
	},
	{
		id:          "case-30",
		insts:       []matrixInstance{mIdle("v0", "old0", 15, 0, 20), mIdle("v1", "old1", 0, 10, 10), mProtected("p1", "prot1", 0, 5)},
		req:         mReq(20, [2]int64{10, 10}),
		wantVictims: []string{"v0"},
	},
	{id: "case-31", insts: []matrixInstance{mLoading("m1", "m", 20, 0)}, res: []matrixReservation{mRes("m1", 20, 0)}, req: mReq(20, [2]int64{})},
	{id: "case-32", insts: []matrixInstance{mSaturated("m", "m", 20, 0)}, req: mReq(20, [2]int64{})},
	{id: "case-33", gpus: [2]matrixGPU{{external: 20}, {external: 20}}, req: mReq(20, [2]int64{})},
	{id: "case-34", req: mReq(30, [2]int64{})},
	{id: "case-35", req: mReq(20, [2]int64{12, 12})},
	{id: "case-36", gpus: [2]matrixGPU{{load: 70}, {load: 10}}, req: mReq(20, [2]int64{})},
	{id: "case-37", gpus: [2]matrixGPU{{active: true}, {}}, req: mReq(20, [2]int64{})},
	{id: "case-38", gpus: [2]matrixGPU{{}, {active: true}}, req: mReq(20, [2]int64{})},
	{id: "case-39", gpus: [2]matrixGPU{{load: 70}, {load: 10}}, req: mReq(20, [2]int64{12, 12})},
	{
		id:          "case-40",
		insts:       []matrixInstance{mIdle("a", "old-a", 10, 0, 60), mIdle("b", "old-b", 10, 0, 30), mIdle("c", "old-c", 0, 20, 15)},
		req:         mReq(20, [2]int64{}),
		wantVictims: []string{"a", "b"},
	},
	// Cases 41-43 assert static preconditions only; FIFO sequencing is covered separately.
	{id: "case-41", insts: []matrixInstance{mBusy("a0", "active0", 20, 0), mBusy("a1", "active1", 0, 20)}, req: mReq(0, [2]int64{20, 20})},
	{id: "case-42", insts: []matrixInstance{mBusy("busy0", "busy", 20, 0)}, req: mReq(20, [2]int64{})},
	{id: "case-43", insts: []matrixInstance{mBusy("a0", "active0", 20, 0), mBusy("a1", "active1", 0, 20)}, req: mReq(0, [2]int64{20, 20})},
}

var matrixSplitOnlyDeficits = map[string][]string{
	"case-15": nil,
	"case-16": nil,
	"case-27": nil,
	"case-28": nil,
	"case-29": nil,
	"case-30": {"gpu-0", "gpu-1"},
	"case-35": nil,
	"case-39": nil,
}

func TestMatrix_PhysicalPlanner(t *testing.T) {
	raw, err := os.ReadFile(matrixFixturePath)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fixture matrixFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	expected := make(map[string]map[string]int, len(fixture.Cases))
	for _, c := range fixture.Cases {
		expected[c.ID] = c.Outputs
	}
	if len(expected) != 43 || len(matrixCases) != 43 {
		t.Fatalf("expected 43 fixture cases and 43 table rows, got %d and %d", len(expected), len(matrixCases))
	}

	seen := make(map[string]bool, len(matrixCases))
	for _, tc := range matrixCases {
		if _, ok := expected[tc.id]; !ok {
			t.Errorf("table case %s missing from fixture", tc.id)
		}
		seen[tc.id] = true
	}
	for id := range expected {
		if !seen[id] {
			t.Errorf("fixture case %s missing from table", id)
		}
	}

	planner := PhysicalPlanner{}
	var observed []matrixObserved
	for _, tc := range matrixCases {
		t.Run(tc.id, func(t *testing.T) {
			snapshot, request := matrixBuild(tc)
			decision := planner.Plan(placementNow, snapshot, request)
			got := matrixOutputs(decision)
			observed = append(observed, matrixObserved{id: tc.id, outputs: got})

			want, ok := expected[tc.id]
			if !ok {
				t.Fatalf("case %s missing from fixture", tc.id)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got outputs %v, want %v (%s/%s: %s)", got, want, decision.Action, decision.Reason, decision.Detail)
			}
			if len(tc.wantVictims) > 0 {
				var victims []string
				for _, victim := range decision.Victims {
					victims = append(victims, victim.Instance)
				}
				if !reflect.DeepEqual(victims, tc.wantVictims) {
					t.Fatalf("got victims %v, want %v", victims, tc.wantVictims)
				}
			}
			if tc.req.single > 0 && tc.req.split0 > 0 && tc.req.split1 > 0 && tc.req.split0+tc.req.split1 < tc.req.single {
				t.Errorf("split total %d below single %d", tc.req.split0+tc.req.split1, tc.req.single)
			}
			if wantDeficits, ok := matrixSplitOnlyDeficits[tc.id]; ok {
				splitReq := Request{
					LogicalID: request.LogicalID,
					Signature: request.Signature,
					Split:     append([]int64(nil), request.Split...),
				}
				alternative := planner.Plan(placementNow, snapshot, splitReq)
				if alternative.Action != ActionLoad {
					t.Fatalf("split-only alternative is %s/%s, want load", alternative.Action, alternative.Reason)
				}
				var gotDeficits []string
				for _, d := range alternative.Deficit {
					gotDeficits = append(gotDeficits, d.GPU)
				}
				if !reflect.DeepEqual(gotDeficits, wantDeficits) {
					t.Errorf("split-only deficit GPUs %v, want %v", gotDeficits, wantDeficits)
				}
			}
		})
	}

	if path := os.Getenv("FULCRO_ACTUAL"); path != "" {
		if err := matrixExport(path, observed); err != nil {
			t.Fatalf("export actual outputs to %s: %v", path, err)
		}
	}
}
