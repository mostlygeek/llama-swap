package usage

import (
	"time"

	"github.com/tidwall/gjson"
)

// gufoExtractor reads Gufo usage. Gufo (owned_by "gufo" in /v1/models, no
// /props endpoint) is a llama.cpp fork whose responses carry the API usage
// block plus a llama-server style timings block. The timings block is
// vanilla except for draft_rounds beside the draft_n / draft_n_accepted
// counters; the usage block adds draft_tokens / draft_tokens_accepted and a
// nested gufo object with draft_rounds again. applyTimings reads the shared
// fields, applyGufoTimings the rest.
type gufoExtractor struct{}

func (gufoExtractor) newParser(path string, start time.Time) usageParser {
	return &gufoParser{start: start, read: apiReaderFor(path), api: newAPIUsage()}
}

type gufoParser struct {
	start   time.Time
	read    apiReader
	api     apiUsage
	block   gjson.Result // last usage block
	timings gjson.Result
}

func (p *gufoParser) event(ev gjson.Result) {
	ev = lastArrayElement(ev)
	p.read(ev, &p.api)
	if b := ev.Get("usage"); b.IsObject() {
		p.block = b
	}
	if t := ev.Get("timings"); t.IsObject() {
		p.timings = t
	}
}

func (p *gufoParser) usage() Usage {
	u := p.api.toUsage(p.start)
	applyTimings(&u, p.timings)
	applyGufoTimings(&u, p.block, p.timings)
	return u
}

// applyGufoTimings maps Gufo's own statistics onto the normalized fields.
// Gufo reports the speculative counters in three places with the same
// values: timings (draft_n, draft_n_accepted, draft_rounds), the usage
// block (draft_tokens, draft_tokens_accepted) and the gufo object nested
// inside it (draft_rounds). The timings block is the precise source, so the
// usage copies only fill in when it is absent or lacks the field.
//
// queue_ms (server-side queue wait before the request started) and
// cache_restore_ms (KV-cache restore before prefill) are the prefill-side
// wait times: real captures confirm ttft_ms ~= max(queue_ms,
// cache_restore_ms) + prompt_ms + first-token time, so both are genuine
// prefill work the wall Duration alone hides. queue_ms is reported only in
// the gufo object; cache_restore_ms lives in the timings block with the
// gufo object as fallback copy.
//
// The rest of the gufo object has no normalized home in TokenMetrics:
// prefill_ms / decode_ms restate the timings prompt_ms / predicted_ms,
// ttft_ms and mean_inter_token_ms duplicate prompt_per_second and
// predicted_per_second, and cache_persist, the queue depths, execution_plan
// and the component_cache accounting are server telemetry, not per-request
// usage.
func applyGufoTimings(u *Usage, block, timings gjson.Result) {
	if ms := timings.Get("cache_restore_ms"); ms.Type == gjson.Number {
		u.Tokens.CacheRestoreMs = int(ms.Int())
	} else if ms := block.Get("gufo.cache_restore_ms"); ms.Type == gjson.Number {
		u.Tokens.CacheRestoreMs = int(ms.Int())
	}
	if ms := block.Get("gufo.queue_ms"); ms.Type == gjson.Number {
		u.Tokens.QueueMs = int(ms.Int())
	}
	if rounds := timings.Get("draft_rounds"); rounds.Type == gjson.Number {
		u.Tokens.DraftRounds = int(rounds.Int())
	} else if rounds := block.Get("gufo.draft_rounds"); rounds.Type == gjson.Number {
		u.Tokens.DraftRounds = int(rounds.Int())
	}
	if u.Tokens.DraftTokens < 0 || u.Tokens.DraftAccTokens < 0 {
		drafted, accepted := block.Get("draft_tokens"), block.Get("draft_tokens_accepted")
		if drafted.Type == gjson.Number && accepted.Type == gjson.Number {
			u.Tokens.DraftTokens = int(drafted.Int())
			u.Tokens.DraftAccTokens = int(accepted.Int())
		}
	}
}
