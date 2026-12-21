package usage

import (
	"time"

	"github.com/tidwall/gjson"
)

// crucibleExtractor reads Crucible's API usage block and llama-server style
// timings. Crucible adds draft_rounds to the speculative decoding counters.
type crucibleExtractor struct{}

func (crucibleExtractor) newParser(path string, start time.Time) usageParser {
	return &crucibleParser{
		apiParser: apiParser{start: start, read: apiReaderFor(path), api: newAPIUsage()},
	}
}

type crucibleParser struct {
	apiParser
	timings gjson.Result
}

func (p *crucibleParser) event(ev gjson.Result) {
	p.apiParser.event(ev)
	if t := ev.Get("timings"); t.IsObject() {
		p.timings = t
	}
}

func (p *crucibleParser) usage() Usage {
	u := p.apiParser.usage()
	applyTimings(&u, p.timings)
	applyCrucibleTimings(&u, p.timings)
	return u
}

func applyCrucibleTimings(u *Usage, timings gjson.Result) {
	if rounds := timings.Get("draft_rounds"); rounds.Type == gjson.Number {
		u.Tokens.DraftRounds = int(rounds.Int())
	}
}
