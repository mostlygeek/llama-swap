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
	if secs := timings.Get("prefill_s").Float(); u.Tokens.PromptPerSecond < 0 && secs > 0 {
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

// reportedMean returns the mean an upstream reports when the field is
// present and numeric, plus whether it is usable at all: non-finite values
// normalize to the unknown sentinel via measuredMean, and negative means
// are treated as not reported. A reported 0 is a valid, measured mean and
// must not be confused with a missing field.
func reportedMean(r gjson.Result) (float64, bool) {
	if !r.Exists() || r.Type != gjson.Number {
		return 0, false
	}
	if m := measuredMean(r.Float()); m >= 0 {
		return m, true
	}
	return 0, false
}

// measuredMean normalizes a mean draft/accept length before it is stored:
// non-finite values (NaN/Inf) would poison the SQLite column (NaN fails the
// NOT NULL constraint and drops the row; Inf makes it unreadable), so they
// become the unknown sentinel instead.
func measuredMean(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return -1
	}
	return v
}

// applyVLLMMetrics applies a vLLM response metrics block. The prompt rate
// is the uncached prompt tokens over time_to_first_token_ms, which vLLM
// measures from when the request was scheduled and excludes queue time; the
// generation rate is 1000 / mean_itl_ms, and speculative_decoding carries
// draft counts when vLLM runs with --per-request-spec-decode-metrics (#1032).
// Both draft counters are required so the acceptance rate is never derived
// from a half-filled object. Mean draft/accept lengths come from the upstream
// when it reports them (1CatRT mean_draft_length / mean_accept_length);
// otherwise they are derived from num_spec_steps when present. Reported
// means are read independently of the step count; only derivation needs
// steps.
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
			steps := spec.Get("num_spec_steps").Float()
			meanDraft := -1.0
			if m, ok := reportedMean(spec.Get("mean_draft_length")); ok {
				meanDraft = m
			} else if steps > 0 {
				meanDraft = measuredMean(drafted.Float() / steps)
			}
			meanAcc := -1.0
			if m, ok := reportedMean(spec.Get("mean_accept_length")); ok {
				meanAcc = m
			} else if steps > 0 {
				meanAcc = measuredMean(accepted.Float() / steps)
			}
			u.Tokens.DraftMeanLength = meanDraft
			u.Tokens.DraftAccMeanLength = meanAcc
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
