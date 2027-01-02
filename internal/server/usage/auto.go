package usage

import (
	"time"

	"github.com/tidwall/gjson"
)

// autoExtractor is used when the upstream is unknown, and for llama-swap
// peers, which pass through whatever their own upstream returns. It reads
// the API usage block and then applies every server's extra fields it finds,
// in this order: oMLX and TabbyAPI usage rates; TensorFold; llama-server
// timings; Crucible draft rounds and Gufo fields (kyojin and radiance extras);
// Hipfire timings; FastFlowLM usage rates; vLLM metrics. Later sources take
// precedence, except FastFlowLM only fills missing rates.
type autoExtractor struct{}

func (autoExtractor) newParser(path string, start time.Time) usageParser {
	return &autoParser{start: start, read: apiReaderFor(path), api: newAPIUsage()}
}

type autoParser struct {
	start       time.Time
	read        apiReader
	api         apiUsage
	block       gjson.Result // last usage block
	timings     gjson.Result
	seconds     gjson.Result // 1Cat-vLLM usage.timings, seconds
	metrics     gjson.Result
	tensorfold  gjson.Result
	speculative gjson.Result
}

func (p *autoParser) event(ev gjson.Result) {
	ev = lastArrayElement(ev)
	p.read(ev, &p.api)
	if b := ev.Get("usage"); b.IsObject() {
		p.block = b
	}
	if t := ev.Get("timings"); t.IsObject() {
		p.timings = t
	}
	if t := ev.Get("usage.timings"); t.IsObject() { // 1Cat-vLLM
		p.seconds = t
	}
	if m := ev.Get("metrics"); m.IsObject() {
		p.metrics = m
	}
	if tf := ev.Get("tensorfold"); tf.IsObject() {
		p.tensorfold = tf
	}
	if sp := ev.Get("speculative"); sp.IsObject() {
		p.speculative = sp
	}
}

func (p *autoParser) usage() Usage {
	u := p.api.toUsage(p.start)
	applyOMLXRates(&u, p.block)
	applyTabbyAPIRates(&u, p.block) // TabbyAPI's fields win when both appear
	applyTensorFold(&u, p.tensorfold, p.speculative)
	applyTimings(&u, p.timings)
	applyCrucibleTimings(&u, p.timings)
	applyGufoTimings(&u, p.block, p.timings)
	applyKyojinDrafts(&u, p.timings)
	applyRadianceTotal(&u, p.timings)
	applyHipfireTimings(&u, p.timings)
	applyFastFlowLMRates(&u, p.block)
	applyVLLMMetrics(&u, p.metrics)
	applySecondsTimings(&u, p.seconds) // last, so it only fills gaps
	return u
}
