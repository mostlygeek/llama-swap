package usage

import "github.com/tidwall/gjson"

// readOpenAIUsage reads the OpenAI usage block:
//
//   - chat/completions, completions, embeddings: usage.prompt_tokens,
//     completion_tokens, prompt_tokens_details.cached_tokens and
//     completion_tokens_details.reasoning_tokens
//   - Responses API: usage (non-streaming) or response.usage (the
//     response.completed event) with input_tokens, output_tokens,
//     input_tokens_details.cached_tokens and
//     output_tokens_details.reasoning_tokens
//   - Realtime API: response.usage in response.done, using input_tokens,
//     output_tokens and input_token_details.cached_tokens
func readOpenAIUsage(ev gjson.Result, u *apiUsage) {
	for _, path := range []string{"usage", "response.usage"} {
		b := ev.Get(path)
		if !b.IsObject() {
			continue
		}
		found := false
		v := b.Get("prompt_tokens")
		if !v.Exists() {
			v = b.Get("input_tokens")
		}
		found = setCount(&u.input, v) || found
		if v.Exists() {
			// Presence is tracked separately from the value: a reported
			// zero prompt count is a real 0, a missing one stays unknown.
			u.inputReported = true
		}
		if v := b.Get("completion_tokens"); v.Exists() {
			found = setCount(&u.output, v) || found
		} else {
			found = setCount(&u.output, b.Get("output_tokens")) || found
		}
		if !setReported(&u.cached, b.Get("prompt_tokens_details.cached_tokens")) {
			if !setReported(&u.cached, b.Get("input_tokens_details.cached_tokens")) {
				setReported(&u.cached, b.Get("input_token_details.cached_tokens"))
			}
		}
		if !setReported(&u.reasoning, b.Get("completion_tokens_details.reasoning_tokens")) {
			setReported(&u.reasoning, b.Get("output_tokens_details.reasoning_tokens"))
		}
		if found {
			u.found = true
		}
	}
}
