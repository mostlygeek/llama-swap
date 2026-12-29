package usage

import (
	"strconv"
	"time"

	"github.com/tidwall/gjson"
)

// tabbyAPIExtractor reads TabbyAPI usage: the OpenAI counts plus rates and
// total time that TabbyAPI adds inside the same usage block.
type tabbyAPIExtractor struct{}

func (tabbyAPIExtractor) newParser(_ string, start time.Time) usageParser {
	return &tabbyAPIParser{start: start, api: newAPIUsage()}
}

type tabbyAPIParser struct {
	start time.Time
	api   apiUsage
	block gjson.Result // last usage block
}

func (p *tabbyAPIParser) event(ev gjson.Result) {
	readOpenAIUsage(ev, &p.api)
	if b := ev.Get("usage"); b.IsObject() {
		p.block = b
	}
}

func (p *tabbyAPIParser) usage() Usage {
	u := p.api.toUsage(p.start)
	applyTabbyAPIRates(&u, p.block)
	return u
}

// applyTabbyAPIRates reads prompt_tokens_per_sec, completion_tokens_per_sec
// and total_time (seconds) from a TabbyAPI usage block. total_time replaces
// the duration when it is longer than wall time.
func applyTabbyAPIRates(u *Usage, block gjson.Result) {
	if rate, ok := tabbyAPIRate(block.Get("prompt_tokens_per_sec")); ok {
		u.Tokens.PromptPerSecond = rate
	}
	if rate, ok := tabbyAPIRate(block.Get("completion_tokens_per_sec")); ok {
		u.Tokens.TokensPerSecond = rate
	}
	if v := block.Get("total_time"); v.Exists() {
		if ms := int(v.Float() * 1000); ms > u.DurationMs {
			u.DurationMs = ms
		}
	}
}

// tabbyAPIRate reads a rate sent as a number or a numeric string. TabbyAPI
// sends "Indeterminate" when the elapsed time is 0, so other strings are an
// unknown rate, not 0.
func tabbyAPIRate(v gjson.Result) (float64, bool) {
	switch v.Type {
	case gjson.Number:
		return v.Num, true
	case gjson.String:
		rate, err := strconv.ParseFloat(v.Str, 64)
		return rate, err == nil
	}
	return 0, false
}
