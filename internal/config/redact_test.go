package config

import (
	"strings"
	"testing"
)

// redactFixture is a config that exercises every redaction path: a top-level
// key list, a nested credential key, a secret inside a cmd string, a secret
// env value next to a harmless one, and a macro whose value is a known token
// format even though its name is innocent.
const redactFixture = `
apiKeys:
  - "sk-frontdoorkey1234567890abcd"
macros:
  hftoken: "hf_AAAAAAAAAAAAAAAAAAAAAAAA"
  modelpath: "/models/qwen3.gguf"
models:
  qwen3:
    cmd: |
      llama-server --model ${modelpath} --api-key sk-inline1234567890abcdef --port ${PORT}
    env:
      - "HF_TOKEN=hf_BBBBBBBBBBBBBBBBBBBBBBBB"
      - "CUDA_VISIBLE_DEVICES=1"
peers:
  upstream1:
    proxy: "http://10.0.0.5:8080"
    apiKey: "peer-shared-secret"
    models: ["remote-model"]
`

func loadRedactFixture(t *testing.T) Config {
	t.Helper()
	cfg, err := LoadConfigFromReader(strings.NewReader(redactFixture))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	return cfg
}

func TestConfig_RedactedYAML_RemovesEveryCredential(t *testing.T) {
	out, found, err := loadRedactFixture(t).RedactedYAML("")
	if err != nil || !found {
		t.Fatalf("RedactedYAML: found=%v err=%v", found, err)
	}

	for _, leak := range []string{
		"sk-frontdoorkey1234567890abcd",
		"sk-inline1234567890abcdef",
		"hf_AAAAAAAAAAAAAAAAAAAAAAAA",
		"hf_BBBBBBBBBBBBBBBBBBBBBBBB",
		"peer-shared-secret",
	} {
		if strings.Contains(out, leak) {
			t.Errorf("redacted config still contains secret %q:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, RedactedPlaceholder) {
		t.Errorf("nothing was redacted:\n%s", out)
	}
}

func TestConfig_RedactedYAML_RedactsGitHubFineGrainedToken(t *testing.T) {
	const token = "github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyzABCDEFGHIJ"
	const yml = `
macros:
  repo: "https://x:` + token + `@github.com/org/repo.git"
models:
  m:
    cmd: "llama-server --port ${PORT}"
    env:
      - "GITHUB_PAT_FILE=/run/pat"
      - "GH=` + token + `"
`
	cfg, err := LoadConfigFromReader(strings.NewReader(yml))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	out, _, err := cfg.RedactedYAML("")
	if err != nil {
		t.Fatalf("RedactedYAML: %v", err)
	}
	if strings.Contains(out, "github_pat_11ABC") {
		t.Errorf("redacted config still contains a fine-grained GitHub token:\n%s", out)
	}

	// A token whose random body contains "hf_" must not be split by the
	// Hugging Face pattern, leaving its first characters behind.
	const hfLike = "github_pat_11ABCDEFG012345678hf_abcdefghijklmnopqrstuvwxyz0123"
	got := scrubTokens("GH=" + hfLike)
	if got != "GH="+RedactedPlaceholder {
		t.Errorf("scrubTokens(%q) = %q, want the whole token redacted", hfLike, got)
	}
}

func TestConfig_RedactedYAML_RedactsGoogleAPIKeyAndAWSTemporaryKeyID(t *testing.T) {
	const googleKey = "AIzaSyA1b2C3d4E5f6G7h8I9j0K_l1M2n3O4p5Q"
	const awsTempKeyID = "ASIAIOSFODNN7EXAMPLE"
	const yml = `
macros:
  gemini: "https://generativelanguage.googleapis.com/v1beta/models?key=` + googleKey + `"
  s3: "` + awsTempKeyID + `"
models:
  m:
    cmd: "llama-server --port ${PORT}"
    env:
      - "GEMINI=` + googleKey + `"
`
	cfg, err := LoadConfigFromReader(strings.NewReader(yml))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	out, _, err := cfg.RedactedYAML("")
	if err != nil {
		t.Fatalf("RedactedYAML: %v", err)
	}
	for _, leak := range []string{googleKey, awsTempKeyID} {
		if strings.Contains(out, leak) {
			t.Errorf("redacted config still contains %q:\n%s", leak, out)
		}
	}
	// A Google key whose body contains another token format (here "sk-") is
	// redacted whole, not cut where the other pattern matched.
	const googleWithSK = "AIzaSy" + "sk-" + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if got := scrubTokens("GEMINI=" + googleWithSK + " next"); got != "GEMINI="+RedactedPlaceholder+" next" {
		t.Errorf("scrubTokens(%q) = %q, want the whole key redacted", googleWithSK, got)
	}
	// Two separate tokens stay two placeholders with the text between them.
	if got := scrubTokens("a " + googleKey + " b " + awsTempKeyID + " c"); got != "a "+RedactedPlaceholder+" b "+RedactedPlaceholder+" c" {
		t.Errorf("scrubTokens kept or merged the wrong text: %q", got)
	}
	// An "AIza" prefix alone, or one too short to be a key, is left alone.
	for _, keep := range []string{"AIza", "AIzaShort"} {
		if got := scrubTokens(keep); got != keep {
			t.Errorf("scrubTokens(%q) = %q, want it unchanged", keep, got)
		}
	}
}

func TestConfig_RedactedYAML_KeepsHarmlessValues(t *testing.T) {
	out, _, err := loadRedactFixture(t).RedactedYAML("")
	if err != nil {
		t.Fatalf("RedactedYAML: %v", err)
	}

	for _, keep := range []string{
		"/models/qwen3.gguf",     // resolved macro value, not a secret
		"CUDA_VISIBLE_DEVICES=1", // non-secret env entry survives intact
		"http://10.0.0.5:8080",   // peer proxy URL is not a credential
	} {
		if !strings.Contains(out, keep) {
			t.Errorf("redacted config dropped harmless value %q:\n%s", keep, out)
		}
	}
}

func TestConfig_RedactedYAML_RedactsCmdFlagButKeepsTheRest(t *testing.T) {
	out, _, err := loadRedactFixture(t).RedactedYAML("models.qwen3")
	if err != nil {
		t.Fatalf("RedactedYAML: %v", err)
	}
	if !strings.Contains(out, "--api-key "+RedactedPlaceholder) {
		t.Errorf("cmd api-key flag not redacted:\n%s", out)
	}
	if !strings.Contains(out, "llama-server --model /models/qwen3.gguf") {
		t.Errorf("cmd was over-redacted, the command itself is gone:\n%s", out)
	}
}

func TestConfig_RedactedYAML_RedactsInlineAuthHeader(t *testing.T) {
	const yml = `
models:
  m:
    cmd: |
      proxy-wrapper --header "Authorization: Bearer sk-headertoken1234567890abcd" --port ${PORT}
`
	cfg, err := LoadConfigFromReader(strings.NewReader(yml))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	out, _, err := cfg.RedactedYAML("models.m")
	if err != nil {
		t.Fatalf("RedactedYAML: %v", err)
	}
	if strings.Contains(out, "sk-headertoken1234567890abcd") {
		t.Errorf("inline Authorization header not redacted:\n%s", out)
	}
	if !strings.Contains(out, "Bearer "+RedactedPlaceholder) {
		t.Errorf("expected the header shape to survive with the token blanked:\n%s", out)
	}
}

func TestConfig_RedactedYAML_PrunesEmptyDefaults(t *testing.T) {
	out, _, err := loadRedactFixture(t).RedactedYAML("")
	if err != nil {
		t.Fatalf("RedactedYAML: %v", err)
	}
	// Zero-value scaffolding the struct carries but the user never set.
	for _, noise := range []string{"store:", "matrix:", "upstream:", "setParams:", "stripParams:", "metadata:"} {
		if strings.Contains(out, noise) {
			t.Errorf("empty default %q should have been pruned:\n%s", noise, out)
		}
	}
	// Real values still present.
	if !strings.Contains(out, "qwen3:") || !strings.Contains(out, "upstream1:") {
		t.Errorf("pruning removed real config:\n%s", out)
	}
}

func TestConfig_RedactedYAML_PathSelectsSubtree(t *testing.T) {
	out, found, err := loadRedactFixture(t).RedactedYAML("peers.upstream1")
	if err != nil || !found {
		t.Fatalf("RedactedYAML: found=%v err=%v", found, err)
	}
	if !strings.Contains(out, "proxy: http://10.0.0.5:8080") {
		t.Errorf("subtree missing expected key:\n%s", out)
	}
	if strings.Contains(out, "models:\n    qwen3") {
		t.Errorf("subtree leaked a sibling section:\n%s", out)
	}
}

func TestConfig_RedactedYAML_UnknownPath(t *testing.T) {
	out, found, err := loadRedactFixture(t).RedactedYAML("models.does-not-exist")
	if err != nil {
		t.Fatalf("RedactedYAML: %v", err)
	}
	if found || out != "" {
		t.Errorf("found=%v out=%q, want not found", found, out)
	}
}

func TestConfig_ConfigTopLevelKeys(t *testing.T) {
	keys := loadRedactFixture(t).ConfigTopLevelKeys()
	joined := strings.Join(keys, ",")
	for _, want := range []string{"models", "peers", "macros", "apiKeys"} {
		if !strings.Contains(joined, want) {
			t.Errorf("top-level keys %v missing %q", keys, want)
		}
	}
}

func TestConfig_RedactedYAML_RedactsURLPassword(t *testing.T) {
	const yml = `
models:
  remote:
    cmd: "llama-server --port ${PORT}"
    proxy: "http://admin:hunter2pass@10.0.0.9:8080"
peers:
  upstream1:
    proxy: "https://svc:peerpass99@llm.example.com"
    models: ["remote-model"]
`
	cfg, err := LoadConfigFromReader(strings.NewReader(yml))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	out, _, err := cfg.RedactedYAML("")
	if err != nil {
		t.Fatalf("RedactedYAML: %v", err)
	}
	for _, leak := range []string{"hunter2pass", "peerpass99"} {
		if strings.Contains(out, leak) {
			t.Errorf("redacted config still contains URL password %q:\n%s", leak, out)
		}
	}
	for _, kept := range []string{
		"http://admin:" + RedactedPlaceholder + "@10.0.0.9:8080",
		"https://svc:" + RedactedPlaceholder + "@llm.example.com",
	} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected %q in redacted config:\n%s", kept, out)
		}
	}
}

func TestScrubTokens_URLPasswordEdgeCases(t *testing.T) {
	for in, want := range map[string]string{
		// net/url takes the last "@" as the host separator.
		"http://user:first@second@host:8080/v1": "http://user:" + RedactedPlaceholder + "@host:8080/v1",
		// An "@" in the query is not userinfo.
		"http://host:8080?x=a@b":  "http://host:8080?x=a@b",
		"http://host:8080#frag@x": "http://host:8080#frag@x",
		// Two URLs on one line are redacted separately.
		"a http://u:p1@h1 b http://v:p2@h2": "a http://u:" + RedactedPlaceholder + "@h1 b http://v:" + RedactedPlaceholder + "@h2",
	} {
		if got := scrubTokens(in); got != want {
			t.Errorf("scrubTokens(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestConfig_RedactedYAML_RedactsUISessionSecret pins that ui.session.secret,
// which seals every browser session, stays out of the redacted config the
// Help agent can read.
func TestConfig_RedactedYAML_RedactsUISessionSecret(t *testing.T) {
	const secret = "a-distinct-session-secret-0123456789"
	cfg, err := LoadConfigFromReader(strings.NewReader("ui:\n  session:\n    secret: " + secret + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "ui.session"} {
		out, _, err := cfg.RedactedYAML(path)
		if err != nil {
			t.Fatalf("RedactedYAML(%q): %v", path, err)
		}
		if strings.Contains(out, secret) || !strings.Contains(out, "[REDACTED]") {
			t.Errorf("RedactedYAML(%q) does not redact the session secret:\n%s", path, out)
		}
	}
}
