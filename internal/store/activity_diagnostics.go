package store

import "slices"

type ActivityTokenRatio struct {
	Numerator   int64 `json:"numerator"`
	Denominator int64 `json:"denominator"`
}

type ActivityLatency struct {
	Samples int     `json:"samples"`
	P50MS   float64 `json:"p50_ms"`
	P95MS   float64 `json:"p95_ms"`
}

func SummarizeActivityLatency(milliseconds []float64) *ActivityLatency {
	if len(milliseconds) == 0 {
		return nil
	}
	slices.Sort(milliseconds)
	return &ActivityLatency{
		Samples: len(milliseconds),
		P50MS:   percentile(milliseconds, 50),
		P95MS:   percentile(milliseconds, 95),
	}
}

type ActivityDiagnosticValues struct {
	Cache     ActivityTokenRatio `json:"cache"`
	Draft     ActivityTokenRatio `json:"draft"`
	Reasoning ActivityTokenRatio `json:"reasoning"`
	Latency   *ActivityLatency   `json:"latency"`
}

type ActivityDiagnosticBucket struct {
	Start int64 `json:"start"`
	ActivityDiagnosticValues
}

type ActivityModelDiagnostics struct {
	Model string `json:"model"`
	ActivityDiagnosticValues
}

type ActivitySpeed struct {
	Samples int     `json:"samples"`
	P10     float64 `json:"p10"`
	P50     float64 `json:"p50"`
	P90     float64 `json:"p90"`
}

func SummarizeActivitySpeed(values []float64) ActivitySpeed {
	slices.Sort(values)
	return ActivitySpeed{
		Samples: len(values),
		P10:     percentile(values, 10),
		P50:     percentile(values, 50),
		P90:     percentile(values, 90),
	}
}

type ActivityPromptSize struct {
	MinTokens int64         `json:"min_tokens"`
	Prefill   ActivitySpeed `json:"prefill"`
	Decode    ActivitySpeed `json:"decode"`
}

type ActivityStatusGroup struct {
	Label    string        `json:"label"`
	Requests int64         `json:"requests"`
	Errors   map[int]int64 `json:"errors"`
}

type ActivityDiagnostics struct {
	Start          int64                      `json:"start"`
	End            int64                      `json:"end"`
	BucketSeconds  int64                      `json:"bucket_seconds"`
	Buckets        []ActivityDiagnosticBucket `json:"buckets"`
	Models         []ActivityModelDiagnostics `json:"models"`
	PromptSizes    []ActivityPromptSize       `json:"prompt_sizes"`
	Routes         []ActivityStatusGroup      `json:"routes"`
	Tasks          []ActivityStatusGroup      `json:"tasks"`
	RecordedModels []RecordedActivityModel    `json:"recorded_models"`
	RecordedTasks  []string                   `json:"recorded_tasks"` // see ActivityOverview
}
