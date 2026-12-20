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

// TestConfig_RedactedYAML_PathKeepsRedaction pins that selecting a path
// inside a credential-bearing field still redacts it. The secrets here match
// no known token format, so only the key-name rules can catch them.
func TestConfig_RedactedYAML_PathKeepsRedaction(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
apiKeys:
  - "plain-front-door-key"
models:
  m1:
    cmd: server --port ${PORT} --api-key plain-cmd-key
    env:
      - "HF_TOKEN=plain-env-token"
peers:
  p1:
    proxy: "http://10.0.0.5:8080"
    apiKey: "plain-peer-key"
    models: ["remote-model"]
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}

	for path, secret := range map[string]string{
		"apiKeys":         "plain-front-door-key",
		"models.m1.cmd":   "plain-cmd-key",
		"models.m1.env":   "plain-env-token",
		"peers.p1":        "plain-peer-key",
		"peers.p1.apiKey": "plain-peer-key",
	} {
		t.Run(path, func(t *testing.T) {
			out, found, err := cfg.RedactedYAML(path)
			if err != nil || !found {
				t.Fatalf("RedactedYAML(%q): found=%v err=%v", path, found, err)
			}
			if strings.Contains(out, secret) {
				t.Errorf("RedactedYAML(%q) leaked %q:\n%s", path, secret, out)
			}
		})
	}
}

func TestConfig_RedactedYAML_PathWithDottedKey(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
models:
  qwen2.5:
    cmd: qwen25-server --port ${PORT}
  qwen2:
    cmd: qwen2-server --port ${PORT}
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}

	for _, path := range []string{"models.qwen2.5", "models.qwen2.5.cmd"} {
		t.Run(path, func(t *testing.T) {
			out, found, err := cfg.RedactedYAML(path)
			if err != nil || !found {
				t.Fatalf("RedactedYAML(%q): found=%v err=%v", path, found, err)
			}
			if !strings.Contains(out, "qwen25-server") || strings.Contains(out, "qwen2-server") {
				t.Errorf("RedactedYAML(%q) selected the wrong model:\n%s", path, out)
			}
		})
	}

	out, found, err := cfg.RedactedYAML("models.qwen2")
	if err != nil || !found || !strings.Contains(out, "qwen2-server") {
		t.Errorf("RedactedYAML(models.qwen2): found=%v err=%v\n%s", found, err, out)
	}
}

// TestConfig_RedactedYAML_ModelIDIsNotASecretKey pins that a model whose ID
// contains a secret hint ("token") keeps its fields readable, while its real
// credentials stay hidden.
func TestConfig_RedactedYAML_ModelIDIsNotASecretKey(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
models:
  tokenizer:
    cmd: tokenizer-server --port ${PORT} --api-key plain-cmd-key
    env:
      - "HF_TOKEN=plain-env-token"
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}

	for _, path := range []string{"", "models.tokenizer", "models.tokenizer.cmd"} {
		t.Run("path="+path, func(t *testing.T) {
			out, found, err := cfg.RedactedYAML(path)
			if err != nil || !found {
				t.Fatalf("RedactedYAML(%q): found=%v err=%v", path, found, err)
			}
			if !strings.Contains(out, "tokenizer-server --port") {
				t.Errorf("RedactedYAML(%q) hid the model's cmd:\n%s", path, out)
			}
			for _, secret := range []string{"plain-cmd-key", "plain-env-token"} {
				if strings.Contains(out, secret) {
					t.Errorf("RedactedYAML(%q) leaked %q:\n%s", path, secret, out)
				}
			}
		})
	}
}

// TestConfig_RedactedYAML_RedactsCmdCredentials pins how cmd and cmdStop are
// redacted: bare and prefixed credential flags, quoted values (escaped quotes
// included), a credential flag followed by another flag, and credential-named
// NAME=value words. Harmless arguments that merely contain a hint word, like
// --tokenizer-path, stay readable.
func TestConfig_RedactedYAML_RedactsCmdCredentials(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
models:
  m1:
    cmd: |
      env HF_TOKEN="ninth tenth" CUDA_VISIBLE_DEVICES=0 server --port ${PORT} --token plain-bare --admin-password "first\" second" --password='third fourth' --auth --api-key plain-after-auth --tokenizer-path /m/tokenizer.json -ngl 99
    cmdStop: |
      stopper --secret "fifth sixth" --auth --api-key plain-stop-key ${PID}
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}

	cmdSecrets := []string{"ninth", "tenth", "plain-bare", "first", "second", "third", "fourth", "plain-after-auth"}
	cmdKept := []string{
		"CUDA_VISIBLE_DEVICES=0", "--port", "--token", "--admin-password",
		"--auth --api-key", "--tokenizer-path /m/tokenizer.json", "-ngl 99",
	}
	stopSecrets := []string{"fifth", "sixth", "plain-stop-key"}

	for _, path := range []string{"", "models.m1", "models.m1.cmd", "models.m1.cmdStop"} {
		t.Run("path="+path, func(t *testing.T) {
			out, found, err := cfg.RedactedYAML(path)
			if err != nil || !found {
				t.Fatalf("RedactedYAML(%q): found=%v err=%v", path, found, err)
			}
			secrets, kept := append(cmdSecrets, stopSecrets...), cmdKept
			switch path {
			case "models.m1.cmd":
				secrets = cmdSecrets
			case "models.m1.cmdStop":
				secrets, kept = stopSecrets, []string{"stopper --secret", "--auth --api-key", "${PID}"}
			}
			for _, secret := range secrets {
				if strings.Contains(out, secret) {
					t.Errorf("leaked %q:\n%s", secret, out)
				}
			}
			for _, k := range kept {
				if !strings.Contains(out, k) {
					t.Errorf("dropped %q, which is not a secret:\n%s", k, out)
				}
			}
		})
	}
}

// TestConfig_RedactedYAML_NestedIDNamedMapIsData pins that only the real ID
// maps are exempt from the secret hints: a "models" map inside metadata is
// ordinary data, so a password field in it is still hidden.
func TestConfig_RedactedYAML_NestedIDNamedMapIsData(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
models:
  m1:
    cmd: server --port ${PORT}
    metadata:
      models:
        password: plain-metadata-secret
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}

	for _, path := range []string{"", "models.m1", "models.m1.metadata.models"} {
		out, found, err := cfg.RedactedYAML(path)
		if err != nil || !found {
			t.Fatalf("RedactedYAML(%q): found=%v err=%v", path, found, err)
		}
		if strings.Contains(out, "plain-metadata-secret") {
			t.Errorf("RedactedYAML(%q) leaked the metadata password:\n%s", path, out)
		}
	}
}

func TestConfig_RedactedYAML_RedactsAuthorizationEnv(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
models:
  m1:
    cmd: server --port ${PORT}
    env:
      - "AUTHORIZATION=Bearer plain-bearer-value"
      - "CUDA_VISIBLE_DEVICES=1"
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}

	for _, path := range []string{"", "models.m1.env"} {
		out, _, err := cfg.RedactedYAML(path)
		if err != nil {
			t.Fatalf("RedactedYAML(%q): %v", path, err)
		}
		if strings.Contains(out, "plain-bearer-value") {
			t.Errorf("RedactedYAML(%q) leaked the bearer value:\n%s", path, out)
		}
		if !strings.Contains(out, "CUDA_VISIBLE_DEVICES=1") {
			t.Errorf("RedactedYAML(%q) hid a harmless env entry:\n%s", path, out)
		}
	}
}
