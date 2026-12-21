package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// RedactedPlaceholder replaces every value the redactor removes.
const RedactedPlaceholder = "[REDACTED]"

// secretKeyHints are substrings matched case-insensitively against a mapping
// key. A matching value -- and everything nested under it -- is replaced with
// RedactedPlaceholder. This covers the structured secrets: apiKeys,
// peers.<id>.apiKey, and any macro or metadata key named like a credential.
// secretKeyNames are mapping keys that hold secrets but are too generic to
// match as substrings: auth[].settings.keys (upstream #1428).
var secretKeyNames = []string{"keys"}

var secretKeyHints = []string{
	"apikey", "api_key", "token", "secret", "password", "passwd", "credential", "bearer",
}

// idMapPaths are the config paths whose children are keyed by user-chosen
// IDs, not field names, so those IDs are never matched against the secret
// hints. Only these exact paths: a "models" map nested in metadata is data.
var idMapPaths = []string{"models", "peers", "groups", "selectors", "profiles", "routing.router.settings.groups"}

// secretValuePatterns match well-known credential formats wherever they land --
// inside a cmd string, an env entry, a macro, or free-form metadata -- so a
// secret is caught even when the key holding it looks innocent. Each pattern is
// specific enough that a model path or ordinary flag will not trip it.
var secretValuePatterns = []*regexp.Regexp{
	// First: its body may contain "hf_" or "sk-", which a later pattern would
	// otherwise replace partway, leaving the start of the token visible.
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`), // GitHub fine-grained tokens
	regexp.MustCompile(`hf_[A-Za-z0-9]{16,}`),          // Hugging Face
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`),        // OpenAI and lookalikes
	regexp.MustCompile(`gh[oprsu]_[A-Za-z0-9]{20,}`),   // GitHub tokens
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`), // Slack
	regexp.MustCompile(`A[KS]IA[0-9A-Z]{16}`),          // AWS access key id, long-term (AKIA) or temporary (ASIA)
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`),        // Google API key, as used by Gemini
}

// cmdAuthHeader captures an inline Authorization header, as people often pass
// one via --header, keeping the scheme and dropping the credential after it.
// Credential flags and NAME=value words are handled by redactCmd.
var cmdAuthHeader = regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*(?:bearer|basic)\s+)(\S+)`)

// credentialWords mark a flag or variable name as holding a credential when
// one of its words, split on "-" and "_", matches exactly. Whole words keep
// --tokenizer-path readable while --token, --api-key and HF_TOKEN are hidden.
var credentialWords = []string{
	"key", "keys", "apikey", "token", "tokens", "secret", "secrets", "password",
	"passwd", "passphrase", "credential", "credentials", "auth", "authorization",
}

// envVarName matches a shell variable name, the NAME in a NAME=value word.
var envVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// urlUserinfoPassword matches the password in a URL's userinfo, as in
// http://user:pass@host, keeping the scheme, user name and "@" around it.
// The password runs to the last "@" before the path, query or fragment, as in
// net/url, so a raw "@" inside it is hidden too; stopping at "?" and "#" keeps
// a "host:port?q=a@b" query from being read as userinfo.
var urlUserinfoPassword = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@?#]*:)[^/\s?#]+@`)

// envSecretName matches the NAME half of a NAME=VALUE env entry whose value
// should be blanked.
var envSecretName = regexp.MustCompile(`(?i)(key|token|secret|password|passwd|credential|auth)`)

// RedactedYAML marshals the effective configuration to YAML with credentials
// removed. Values shown are the resolved ones: defaults filled in, ${env.*}
// and macro references already expanded. Empty strings, maps and slices are
// dropped; false and 0 are kept.
//
// When path is non-empty it selects a subtree by dotted key, for example
// "models" or "models.qwen2.5"; found is false when the path does not resolve.
// Redaction applies the same way whichever subtree is selected.
//
// Redaction is layered: a value under a credential-named key is dropped whole,
// cmd/cmdStop strings and env entries have their secret arguments blanked, and
// any recognizable credential token is scrubbed wherever it appears.
func (c Config) RedactedYAML(path string) (out string, found bool, err error) {
	// Grant-hook header values and `when:` expressions carry credential
	// material; scrub them before marshaling (upstream #1492).
	c.Grants = redactedGrantHooks(c.Grants)
	marshaled, err := yaml.Marshal(c) // #nosec G117 -- marshals config only as the first step of RedactedYAML, which then scrubs credential keys
	if err != nil {
		return "", false, fmt.Errorf("marshaling config: %w", err)
	}

	var tree any
	if err := yaml.Unmarshal(marshaled, &tree); err != nil {
		return "", false, fmt.Errorf("re-parsing config: %w", err)
	}

	// Redact before selecting: the rules key off field names such as env, cmd
	// and apiKeys, which a path that lands inside them would otherwise lose.
	node := redactValue(nil, tree)
	if path != "" {
		node, found = navigateConfig(node, strings.Split(path, "."))
		if !found {
			return "", false, nil
		}
	}

	// Drop zero-value defaults the struct carries so the output is the settings
	// that are actually set. Without this even a two-model config expands to
	// hundreds of lines of empty timeouts/filters/capabilities blocks and blows
	// past the tool result cap.
	rendered, _ := pruneEmpty(node)

	buf, err := yaml.Marshal(rendered)
	if err != nil {
		return "", false, fmt.Errorf("marshaling redacted config: %w", err)
	}
	return string(buf), true, nil
}

// pruneEmpty removes nil, empty strings, empty maps and empty slices. Booleans
// and numbers are kept: they are compact and a false or 0 can be deliberate.
func pruneEmpty(v any) (any, bool) {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if pv, empty := pruneEmpty(val); !empty {
				out[k] = pv
			}
		}
		return out, len(out) == 0
	case []any:
		out := make([]any, 0, len(t))
		for _, val := range t {
			if pv, empty := pruneEmpty(val); !empty {
				out = append(out, pv)
			}
		}
		return out, len(out) == 0
	case string:
		return t, t == ""
	case nil:
		return nil, true
	default:
		return v, false
	}
}

// ConfigTopLevelKeys lists the keys available at the root of RedactedYAML, so a
// caller can suggest valid paths when one does not resolve.
func (c Config) ConfigTopLevelKeys() []string {
	marshaled, err := yaml.Marshal(c) // #nosec G117 -- marshals config only as the first step of RedactedYAML, which then scrubs credential keys
	if err != nil {
		return nil
	}
	var tree map[string]any
	if err := yaml.Unmarshal(marshaled, &tree); err != nil {
		return nil
	}
	keys := make([]string, 0, len(tree))
	for k := range tree {
		keys = append(keys, k)
	}
	return keys
}

// navigateConfig follows the dot-split path segments through nested maps.
// Keys may themselves contain dots, as model IDs like qwen2.5 do, so at each
// level the longest run of segments that names an existing key wins.
func navigateConfig(node any, keys []string) (any, bool) {
	if len(keys) == 0 {
		return node, true
	}
	m, ok := node.(map[string]any)
	if !ok {
		return nil, false
	}
	for n := len(keys); n > 0; n-- {
		if child, ok := m[strings.Join(keys[:n], ".")]; ok {
			if found, ok := navigateConfig(child, keys[n:]); ok {
				return found, true
			}
		}
	}
	return nil, false
}

// redactValue redacts v, found at path in the config tree. The last path
// element is the field name the rules key off; an ID under an ID map is
// recorded as "" so it never counts as one.
func redactValue(path []string, v any) any {
	key := ""
	if len(path) > 0 {
		key = path[len(path)-1]
	}
	if isSecretKey(key) {
		return redactWhole(v)
	}
	switch t := v.(type) {
	case map[string]any:
		// Under an ID map the keys are names the user chose, so a model
		// called "tokenizer" must not be blanked as if it were a token.
		idMap := slices.Contains(idMapPaths, strings.Join(path, "."))
		out := make(map[string]any, len(t))
		for k, val := range t {
			child := k
			if idMap {
				child = ""
			}
			out[k] = redactValue(append(slices.Clone(path), child), val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			// Sequence elements keep the parent key: env stays "env", and a
			// bare list like apiKeys is already handled by isSecretKey above.
			out[i] = redactValue(path, val)
		}
		return out
	case string:
		return redactString(key, t)
	default:
		return v
	}
}

func redactWhole(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k := range t {
			out[k] = RedactedPlaceholder
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i := range t {
			out[i] = RedactedPlaceholder
		}
		return out
	case nil:
		return nil
	default:
		return RedactedPlaceholder
	}
}

func redactString(key, s string) string {
	if strings.EqualFold(key, "proxy") && strings.HasPrefix(s, "tailcat://") {
		return "tailcat://" + RedactedPlaceholder
	}
	switch strings.ToLower(key) {
	case "cmd", "cmdstop":
		s = cmdAuthHeader.ReplaceAllString(redactCmd(s), "${1}"+RedactedPlaceholder)
	case "env":
		if i := strings.IndexByte(s, '='); i > 0 && envSecretName.MatchString(s[:i]) {
			return s[:i+1] + RedactedPlaceholder
		}
	}
	return scrubTokens(s)
}

// redactCmd blanks credentials in a cmd or cmdStop string while leaving the
// rest of it as written. It hides the value of a credential-named flag, given
// as --token=v or --token v, and of a credential-named NAME=value word, as in
// "env HF_TOKEN=v server". A flag never takes a following -flag as its value,
// so "--auth --api-key v" still hides v.
func redactCmd(s string) string {
	words := cmdWords(s)
	var cuts [][2]int
	for i := 0; i < len(words); i++ {
		w := words[i]
		word := s[w[0]:w[1]]
		eq := strings.IndexByte(word, '=')
		if strings.HasPrefix(word, "-") {
			name := word
			if eq >= 0 {
				name = word[:eq]
			}
			if !isCredentialName(strings.TrimLeft(name, "-")) {
				continue
			}
			if eq >= 0 {
				cuts = append(cuts, [2]int{w[0] + eq + 1, w[1]})
			} else if i+1 < len(words) && s[words[i+1][0]] != '-' {
				cuts = append(cuts, words[i+1])
				i++ // the value is consumed; don't read it as a word of its own
			}
		} else if eq > 0 && envVarName.MatchString(word[:eq]) && isCredentialName(word[:eq]) {
			cuts = append(cuts, [2]int{w[0] + eq + 1, w[1]})
		}
	}
	// Splice from the end so the earlier offsets stay valid.
	for j := len(cuts) - 1; j >= 0; j-- {
		if c := cuts[j]; c[0] < c[1] {
			s = s[:c[0]] + RedactedPlaceholder + s[c[1]:]
		}
	}
	return s
}

// cmdWords splits s into shell words the way the launcher's shlex does, and
// returns each word's byte span: whitespace separates words, '...' is
// literal, "..." honours backslash escapes, and a backslash outside quotes
// escapes the next byte. An unterminated quote runs to the end of s.
func cmdWords(s string) [][2]int {
	isSpace := func(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }
	var words [][2]int
	i := 0
	for {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			return words
		}
		start := i
		for i < len(s) && !isSpace(s[i]) {
			switch s[i] {
			case '\\':
				i += 2
			case '\'':
				i++
				for i < len(s) && s[i] != '\'' {
					i++
				}
				i++
			case '"':
				i++
				for i < len(s) && s[i] != '"' {
					if s[i] == '\\' {
						i++
					}
					i++
				}
				i++
			default:
				i++
			}
		}
		i = min(i, len(s))
		words = append(words, [2]int{start, i})
	}
}

func isCredentialName(name string) bool {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return r == '-' || r == '_' })
	for _, w := range words {
		if slices.Contains(credentialWords, w) {
			return true
		}
	}
	return false
}

func scrubTokens(s string) string {
	// Find every pattern's matches in the original string first and redact
	// overlapping or touching ranges as one, so a pattern that matches inside
	// another credential (an "sk-" run inside a Google key) cannot leave the
	// rest of that credential visible.
	var spans [][]int
	for _, re := range secretValuePatterns {
		spans = append(spans, re.FindAllStringIndex(s, -1)...)
	}
	if len(spans) > 0 {
		slices.SortFunc(spans, func(a, b []int) int { return a[0] - b[0] })
		var out strings.Builder
		last, end := 0, -1
		for _, span := range spans {
			if end >= 0 && span[0] <= end {
				end = max(end, span[1])
				continue
			}
			if end >= 0 {
				out.WriteString(RedactedPlaceholder)
				last = end
			}
			out.WriteString(s[last:span[0]])
			end = span[1]
		}
		out.WriteString(RedactedPlaceholder)
		out.WriteString(s[end:])
		s = out.String()
	}
	return urlUserinfoPassword.ReplaceAllString(s, "${1}"+RedactedPlaceholder+"@")
}

func isSecretKey(key string) bool {
	if key == "" {
		return false
	}
	lower := strings.ToLower(key)
	if slices.Contains(secretKeyNames, lower) {
		return true
	}
	for _, hint := range secretKeyHints {
		if strings.Contains(lower, hint) {
			return true
		}
	}
	return false
}
