package store

import (
	"math"
	"sort"
	"time"
)

// TokenMetrics holds token usage and performance metrics. Every upstream's
// numbers are normalized to the meanings below; -1 means not reported.
type TokenMetrics struct {
	// CachedTokens is the part of InputTokens served from the prompt cache
	// instead of being processed.
	CachedTokens int `json:"cache_tokens"`
	// DraftTokens is the number of speculative tokens drafted and
	// DraftAccTokens how many of them were accepted.
	DraftTokens    int `json:"draft_tokens"`
	DraftAccTokens int `json:"draft_acc_tokens"`
	// DraftRounds is the number of speculative decoding rounds. Only some
	// servers report it (e.g. TensorFold); -1 means not reported.
	DraftRounds int `json:"draft_rounds"`
	// InputTokens is the whole prompt, cached tokens included.
	InputTokens int `json:"input_tokens"`
	// OutputTokens is every generated token, reasoning included.
	OutputTokens int `json:"output_tokens"`
	// PromptMs and DecodeMs are the server-reported durations of the
	// prefill and decode phases. Servers that split their timings report
	// them; -1 means not reported.
	PromptMs int `json:"prompt_ms"`
	DecodeMs int `json:"decode_ms"`
	// QueueMs is how long the request waited in the server queue before
	// processing, and CacheRestoreMs how long KV-cache state was restored
	// before prefill. Only Gufo reports either; -1 means not reported.
	QueueMs        int `json:"queue_ms"`
	CacheRestoreMs int `json:"cache_restore_ms"`
	// ReasoningTokens is the reasoning share of OutputTokens.
	ReasoningTokens int `json:"reasoning_tokens"`
	// PromptPerSecond is the prefill rate: uncached prompt tokens
	// (InputTokens - CachedTokens) per second of prompt processing.
	PromptPerSecond float64 `json:"prompt_per_second"`
	// TokensPerSecond is the decode rate: OutputTokens per second of
	// generation, prefill time excluded.
	TokensPerSecond float64 `json:"tokens_per_second"`
}

// ActivityLogEntry represents parsed token statistics from llama-server logs.
type ActivityLogEntry struct {
	ID        int       `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Src       string    `json:"src"`
	Model     string    `json:"model"`
	// Task is the kind of inference (chat, embedding, ...); see hint.Task.
	Task string `json:"task,omitempty"`
	// Route is "local" or "peer"; PeerID names the peer for peer requests.
	Route           string       `json:"route,omitempty"`
	PeerID          string       `json:"peer_id,omitempty"`
	ReqPath         string       `json:"req_path"`
	RespContentType string       `json:"resp_content_type"`
	RespStatusCode  int          `json:"resp_status_code"`
	Tokens          TokenMetrics `json:"tokens"`
	DurationMs      int          `json:"duration_ms"`
	// CaptureID names this row's request/response capture, or is empty
	// when none was taken. A set CaptureID does not guarantee the capture
	// still exists: captures are pruned by size. HasCapture reports that.
	CaptureID  string `json:"capture_id,omitempty"`
	HasCapture bool   `json:"has_capture"`
	// Pinned is a fork-extension overlay: the user flagged this row's
	// capture to survive pruning. It is set by the server when listing, not
	// stored on the row.
	Pinned   bool              `json:"pinned"`
	ErrorMsg string            `json:"error_msg,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// ActivityFilter narrows which activity rows a query matches. The zero value
// matches every row, and each field is independent: set fields are ANDed.
type ActivityFilter struct {
	Models     []string       // model IN (...); blank entries are ignored, empty matches all models
	ModelScope []string       // same filter using qualified peer model IDs
	Start      time.Time      // inclusive lower bound on Timestamp; zero is unbounded
	End        time.Time      // inclusive upper bound on Timestamp; zero is unbounded
	BucketZone *time.Location // graph bucket alignment; nil uses UTC
	MinID      int            // inclusive lower bound on ID; 0 is unbounded
	MaxID      int            // inclusive upper bound on ID; 0 is unbounded
	SrcPrefix  string         // literal source prefix; empty matches every source
}

// ActivityQuery selects one page of activity rows.
type ActivityQuery struct {
	ActivityFilter
	Limit int
	Page  int
	Sort  string // sort key from ActivitySortKeys, empty defaults to "id"
	Order string // "asc" or "desc", empty defaults to "desc"
}

// DefaultActivityLimit is the page size used when a query does not set one.
const DefaultActivityLimit = 25

// WithDefaults returns a copy of the query with Page and Limit clamped to
// usable values: Page is at least 1 and Limit defaults to
// DefaultActivityLimit. Repositories apply it before running a query.
func (q ActivityQuery) WithDefaults() ActivityQuery {
	if q.Page < 1 {
		q.Page = 1
	}
	if q.Limit < 1 {
		q.Limit = DefaultActivityLimit
	}
	return q
}

// activitySortKeys whitelists the sortable API keys. Keys mirror the UI
// column ids. Each repository maps them onto its own storage columns, so
// user-supplied sort input never reaches a backend as raw column names.
var activitySortKeys = []string{
	"id",
	"time",
	"model",
	"src",
	"task",
	"req_path",
	"resp_status_code",
	"resp_content_type",
	"cached",
	"prompt",
	"generated",
	"drafted",
	"draft_acc_per_round",
	"draft_per_round",
	"prompt_ms",
	"decode_ms",
	"queue_ms",
	"cache_restore_ms",
	"prompt_speed",
	"gen_speed",
	"duration",
}

// ActivitySortKeys returns the sort keys accepted by ActivityQuery.Sort.
func ActivitySortKeys() []string {
	return append([]string(nil), activitySortKeys...)
}

// ValidActivitySortKey reports whether key is accepted by ActivityQuery.Sort.
func ValidActivitySortKey(key string) bool {
	for _, k := range activitySortKeys {
		if k == key {
			return true
		}
	}
	return false
}

// activitySortColumns maps each accepted sort key onto the SQL column the
// sqlite backend sorts by. It mirrors sqlite's own map; exposed so API
// handlers can validate and echo the effective sort (fork extension).
var activitySortColumns = map[string]string{
	"id":                "id",
	"time":              "ts_created",
	"model":             "model_id",
	"src":               "src",
	"task":              "task",
	"req_path":          "req_path",
	"resp_status_code":  "resp_status_code",
	"resp_content_type": "resp_content_type",
	"cached":            "cache_tokens",
	"prompt":            "input_tokens",
	"generated":         "output_tokens",
	"drafted":           "draft_tokens",
	"prompt_speed":      "prompt_per_second",
	"gen_speed":         "tokens_per_second",
	"duration":          "duration_ms",
	"prompt_ms":         "prompt_ms",
	"decode_ms":         "decode_ms",
	"queue_ms":          "queue_ms",
	"cache_restore_ms":  "cache_restore_ms",
}

// ActivitySortColumn returns the SQL column for a sortable API key and whether
// the key is valid (fork extension kept from the pre-port store API).
func ActivitySortColumn(key string) (string, bool) {
	col, ok := activitySortColumns[key]
	return col, ok
}

// ActivityPage is one page of a List result.
type ActivityPage struct {
	Data       []ActivityLogEntry `json:"data"`
	Page       int                `json:"page"`
	Limit      int                `json:"limit"`
	Total      int                `json:"total"`
	TotalPages int                `json:"total_pages"`
}

// TotalPages returns how many pages of size limit are needed for total rows.
// It is zero when there are no rows or the limit is not positive.
func TotalPages(total, limit int) int {
	if total == 0 || limit <= 0 {
		return 0
	}
	return int(math.Ceil(float64(total) / float64(limit)))
}

// ActivityStatsQuery narrows a Stats call. An empty Model matches all models.
type ActivityStatsQuery struct {
	Model string
}

// ActivityStats are aggregate totals and speed histograms over activity rows.
type ActivityStats struct {
	TotalRequests       int            `json:"total_requests"`
	TotalInputTokens    int            `json:"total_input_tokens"`
	TotalOutputTokens   int            `json:"total_output_tokens"`
	TotalCacheTokens    int            `json:"total_cache_tokens"`
	PromptHistogram     *HistogramData `json:"prompt_histogram"`
	GenerationHistogram *HistogramData `json:"gen_histogram"`

	// Fork extensions consumed by the Stats page: the recorded time range
	// and per-model rollups. Models covers every recorded model when the
	// query is unfiltered.
	FirstTimestamp *time.Time           `json:"first_timestamp,omitempty"`
	LastTimestamp  *time.Time           `json:"last_timestamp,omitempty"`
	Models         []ActivityModelStats `json:"models,omitempty"`
}

// ActivityModelStats is one model's rollup for the Stats page (fork
// extension, kept from the pre-port store API).
type ActivityModelStats struct {
	Model           string    `json:"model"`
	Requests        int       `json:"requests"`
	InputTokens     int       `json:"input_tokens"`
	OutputTokens    int       `json:"output_tokens"`
	CachedTokens    int       `json:"cached_tokens"`
	AvgPromptSpeed  *float64  `json:"avg_prompt_speed"`
	AvgGenSpeed     *float64  `json:"avg_gen_speed"`
	TotalDurationMs int64     `json:"total_duration_ms"`
	LastUsed        time.Time `json:"last_used"`
}

// ActivityUsage sums the reported token counts and counts recorded requests.
// Cached tokens are included in input tokens. TimedInputTokens counts uncached
// input with a known or estimated prefill time. TimedOutputTokens does the
// same for decode time. PromptMs and DecodeMs sum those respective times.
type ActivityUsage struct {
	Requests          int64   `json:"requests"`
	HTTPError         int64   `json:"http_errors"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	CacheTokens       int64   `json:"cache_tokens"`
	TimedInputTokens  int64   `json:"timed_input_tokens"`
	TimedOutputTokens int64   `json:"timed_output_tokens"`
	PromptMs          float64 `json:"prompt_ms"`
	DecodeMs          float64 `json:"decode_ms"`
}

func (u *ActivityUsage) Add(other ActivityUsage) {
	u.Requests += other.Requests
	u.HTTPError += other.HTTPError
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CacheTokens += other.CacheTokens
	u.TimedInputTokens += other.TimedInputTokens
	u.TimedOutputTokens += other.TimedOutputTokens
	u.PromptMs += other.PromptMs
	u.DecodeMs += other.DecodeMs
}

type ActivityUsageBucket struct {
	Start int64 `json:"start"` // unix seconds
	ActivityUsage
}

type ActivityModelUsage struct {
	Model string `json:"model"`
	ActivityUsage
}

type RecordedActivityModel struct {
	ID     string `json:"id"`
	PeerID string `json:"peer_id,omitempty"`
}

type ActivityOverview struct {
	Start          int64                   `json:"start"` // unix seconds
	End            int64                   `json:"end"`
	BucketSeconds  int64                   `json:"bucket_seconds"`
	Buckets        []ActivityUsageBucket   `json:"buckets"`
	HourlyTokens   []ActivityUsageBucket   `json:"hourly_tokens,omitempty"`
	Models         []ActivityModelUsage    `json:"models"`
	RecordedModels []RecordedActivityModel `json:"recorded_models"`
}

// HistogramData is a binned distribution with percentile summaries.
type HistogramData struct {
	Bins    []int   `json:"bins"`
	Min     float64 `json:"min"`
	Max     float64 `json:"max"`
	BinSize float64 `json:"binSize"`
	P50     float64 `json:"p50"`
	P95     float64 `json:"p95"`
	P99     float64 `json:"p99"`
}

// NewHistogram bins values into between 5 and 20 equal-width buckets (Sturges'
// rule) and computes the p50/p95/p99 percentiles. It returns nil for no
// values, and a single bucket with a zero BinSize when every value is equal.
// The input is not modified.
func NewHistogram(values []float64) *HistogramData {
	if len(values) == 0 {
		return nil
	}

	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	minVal := sorted[0]
	maxVal := sorted[len(sorted)-1]

	p50 := percentile(sorted, 50)
	p95 := percentile(sorted, 95)
	p99 := percentile(sorted, 99)

	if minVal == maxVal {
		return &HistogramData{
			Bins:    []int{len(values)},
			Min:     minVal,
			Max:     maxVal,
			BinSize: 0,
			P50:     p50,
			P95:     p95,
			P99:     p99,
		}
	}

	const minBins = 5
	const maxBins = 20
	sturges := int(math.Ceil(math.Log2(float64(len(values))))) + 1
	binCount := min(maxBins, max(minBins, sturges))
	binSize := (maxVal - minVal) / float64(binCount)

	bins := make([]int, binCount)
	for _, value := range values {
		idx := min(int(math.Floor((value-minVal)/binSize)), binCount-1)
		bins[idx]++
	}

	return &HistogramData{
		Bins:    bins,
		Min:     minVal,
		Max:     maxVal,
		BinSize: binSize,
		P50:     p50,
		P95:     p95,
		P99:     p99,
	}
}

// percentile linearly interpolates the p-th percentile of sorted values.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := (p / 100) * float64(len(sorted)-1)
	lower := int(math.Floor(rank))
	upper := int(math.Ceil(rank))
	fraction := rank - float64(lower)
	return sorted[lower] + fraction*(sorted[upper]-sorted[lower])
}
