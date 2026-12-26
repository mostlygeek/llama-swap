package usage

import (
	"math"
	"time"

	"github.com/tidwall/gjson"
)

// vllmExtractor reads the API usage block plus vLLM's metrics block, and
// 1Cat-vLLM's seconds-based usage.timings block as a rate fallback.
type vllmExtractor struct{}

func (vllmExtractor) newParser(path string, start time.Time) usageParser {
	return &vllmParser{start: start, read: apiReaderFor(path), api: newAPIUsage()}
}

type vllmParser struct {
	start   time.Time
	read    apiReader
	api     apiUsage
	metrics gjson.Result
	timings gjson.Result // 1Cat-vLLM: durations in seconds, nested under usage
}

func (p *vllmParser) event(ev gjson.Result) {
	p.read(ev, &p.api)
	if m := ev.Get("metrics"); m.IsObject() {
		p.metrics = m
	}
	if t := ev.Get("usage.timings"); t.IsObject() {
		p.timings = t
	}
}

func (p *vllmParser) usage() Usage {
	u := p.api.toUsage(p.start)
	applyVLLMMetrics(&u, p.metrics)
	applySecondsTimings(&u, p.timings) // fills the rates metrics left unknown
	return u
}

// applySecondsTimings applies 1Cat-vLLM's timings block, a set of phase
// durations in seconds nested under the usage block ("usage.timings"). It
// is the rate fallback for responses with no top-level metrics object:
// prompt rate is the uncached prompt tokens over prefill_s, generation rate
// the output tokens over decode_s (the same phase math as
// applyVLLMMetrics), so the rates stay unknown when a duration is missing
// or non-positive. Only values still unknown are replaced, so metrics wins
// when both are present.
func applySecondsTimings(u *Usage, timings gjson.Result) {
	if !timings.Exists() {
		return
	}
	u.Found = true
	// The prompt rate needs the prompt count to have been reported: a
	// missing count is filled from cache counts during normalization, and
	// dividing would report a real 0 (or negative) rate instead of
	// leaving it unknown (0 is a real answer, -1 means not reported).
	// A reported zero count yields a real 0 rate, and a fully cached
	// prompt (InputTokens == CachedTokens > 0) also stays a real 0.
	if secs := timings.Get("prefill_s").Float(); u.inputReported && u.Tokens.PromptPerSecond < 0 && secs > 0 {
		// Uncached prompt tokens over the prefill time; 0 when the prompt
		// is fully cached, matching applyVLLMMetrics.
		uncached := u.Tokens.InputTokens - max(u.Tokens.CachedTokens, 0)
		if rate := float64(uncached) / secs; !math.IsNaN(rate) && !math.IsInf(rate, 0) {
			u.Tokens.PromptPerSecond = rate
		}
	}
	if secs := timings.Get("decode_s").Float(); u.Tokens.TokensPerSecond < 0 && secs > 0 {
		if rate, ok := tokensPerSecond(u.Tokens.OutputTokens, secs); ok {
			u.Tokens.TokensPerSecond = rate
		}
	}
}

// applyVLLMMetrics applies a vLLM response metrics block. The prompt rate
// is the uncached prompt tokens over time_to_first_token_ms, which vLLM
// measures from when the request was scheduled and excludes queue time; the
// generation rate is 1000 / mean_itl_ms, and speculative_decoding carries
// draft counts when vLLM runs with --per-request-spec-decode-metrics (#1032).
// Both draft counters are required so the acceptance rate is never derived
// from a half-filled object.
func applyVLLMMetrics(u *Usage, metrics gjson.Result) {
	if !metrics.Exists() {
		return
	}
	u.Found = true
	if spec := metrics.Get("speculative_decoding"); spec.Exists() {
		drafted, accepted := spec.Get("num_draft_tokens"), spec.Get("num_accepted_draft_tokens")
		if drafted.Exists() && accepted.Exists() {
			u.Tokens.DraftTokens = int(drafted.Int())
			u.Tokens.DraftAccTokens = int(accepted.Int())
		}
	}
	if ttft := metrics.Get("time_to_first_token_ms").Float(); ttft > 0 {
		cached := max(u.Tokens.CachedTokens, 0)
		u.Tokens.PromptPerSecond = float64(u.Tokens.InputTokens-cached) / (ttft / 1000)
	}
	if itl := metrics.Get("mean_itl_ms").Float(); itl > 0 {
		u.Tokens.TokensPerSecond = 1000 / itl
	}
}
