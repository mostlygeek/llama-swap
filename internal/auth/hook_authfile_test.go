package auth

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAuthFile = `
roles:
  - name: coder
    grants:
      - inference
      - model: "qwen**"
  - name: admin
    grants:
      - operator
keys:
  - name: assistant
    key: key-assistant
    roles: [coder]
    grants:
      - model: "peer/deepseek-*"
  - name: ops
    key: key-ops
    roles: [admin]
  - name: ci
    key: key-ci
    grants:
      - inference
      - model: "ci-*"
`

func TestAuth_AuthFileParse(t *testing.T) {
	entries, err := parseAuthFile([]byte(testAuthFile))
	require.NoError(t, err)
	require.Len(t, entries, 3)

	bag := func(e authFileEntry) *grant.Bag { return e.grants }

	assistant := bag(entries[0])
	assert.Equal(t, "assistant", entries[0].name)
	assert.True(t, assistant.Has(grant.Inference), "from role")
	assert.True(t, assistant.Has(grant.Model("qwen-7b")), "from role")
	assert.True(t, assistant.Has(grant.Model("peer/deepseek-v3")), "own grant")
	assert.False(t, assistant.Has(grant.Operator))
	assert.False(t, assistant.Has(grant.Model("llama")))

	assert.True(t, bag(entries[1]).Has(grant.Operator), "from role")
	assert.True(t, bag(entries[2]).Has(grant.Model("ci-small")))
	assert.False(t, bag(entries[2]).Has(grant.Model("qwen-7b")))

	_, err = parseAuthFile([]byte("keys: []\n"))
	assert.NoError(t, err, "a file with no keys is valid")
}

func TestAuth_AuthFileParseErrors(t *testing.T) {
	cases := []struct {
		name, file, want string
	}{
		{"empty file", "", "file is empty"},
		{"two documents", "keys: []\n---\nkeys: []\n", "single YAML document"},
		{"unknown top-level field", "key: []\n", "line 1: unknown field, valid fields are: roles, keys"},
		{"unknown key field", "keys:\n  - {name: a, key: k, grant: [operator]}\n", "line 2: unknown field, valid fields are: name, key, roles, grants"},
		{"wrong type", "keys:\n  - {name: a, key: k, roles: coder}\n", "line 2: cannot unmarshal !!str into []string"},
		{"field twice", "keys:\n  - {name: a, key: k, grants: [operator], name: b}\n", "line 2: field already set at line 2"},
		{"syntax error", "keys: [\n", "yaml: line 1:"},
		{"unknown grant", "keys:\n  - {name: a, key: k, grants: [admin]}\n", "line 2: unknown grant, valid grants are:"},
		{"flag with value", "keys:\n  - {name: a, key: k, grants: [{operator: yes}]}\n", `grant "operator" takes no value`},
		{"typed without value", "keys:\n  - {name: a, key: k, grants: [model]}\n", `grant "model" needs a value`},
		{"empty pattern", "keys:\n  - {name: a, key: k, grants: [{model: \"\"}]}\n", "model pattern cannot be empty"},
		{"grant two entries", "keys:\n  - {name: a, key: k, grants: [{model: a, operator: b}]}\n", "a grant is a name"},
		{"grants not a list", "keys:\n  - {name: a, key: k, grants: operator}\n", "grants must be a list"},
		{"key name missing", "keys:\n  - {key: k, grants: [operator]}\n", "keys[0]: name is required"},
		{"key name characters", "keys:\n  - {name: a b, key: k, grants: [operator]}\n", "may only use"},
		{"key name duplicate", "keys:\n  - {name: a, key: k1, grants: [operator]}\n  - {name: a, key: k2, grants: [operator]}\n", `keys[1]: name "a" is used more than once`},
		{"key missing", "keys:\n  - {name: a, grants: [operator]}\n", "keys[0] (a): key: api key cannot be empty"},
		{"key with space", "keys:\n  - {name: a, key: k k, grants: [operator]}\n", "cannot contain spaces"},
		{"duplicate key", "keys:\n  - {name: a, key: k, grants: [operator]}\n  - {name: b, key: k, grants: [operator]}\n", `keys[1] (b): key: same key as "a"`},
		{"no grants", "keys:\n  - {name: a, key: k}\n", "keys[0] (a): no grants"},
		{"plain key empty", "keys:\n  - {name: a, key: \"plain:\", grants: [operator]}\n", "keys[0] (a): key: api key cannot be empty"},
		{"plain key with space", "keys:\n  - {name: a, key: \"plain:k k\", grants: [operator]}\n", "keys[0] (a): key: api key cannot contain spaces"},
		{"unknown prefix", "keys:\n  - {name: a, key: \"abc:def\", grants: [operator]}\n", `keys[0] (a): key: the part before ":" is not sha256 or plain; write a key that contains ":" as plain:<key>`},
		{"prefix in upper case", "keys:\n  - {name: a, key: \"SHA256:" + sha256Hex("k") + "\", grants: [operator]}\n", "is not sha256 or plain"},
		{"another hash", "keys:\n  - {name: a, key: \"sha384:" + strings.Repeat("0", 96) + "\", grants: [operator]}\n", "is not sha256 or plain"},
		{"space before prefix", "keys:\n  - {name: a, key: \" sha256:" + sha256Hex("k") + "\", grants: [operator]}\n", "is not sha256 or plain"},
		{"space after prefix", "keys:\n  - {name: a, key: \"sha256 :" + sha256Hex("k") + "\", grants: [operator]}\n", "is not sha256 or plain"},
		{"empty prefix", "keys:\n  - {name: a, key: \":k\", grants: [operator]}\n", "is not sha256 or plain"},
		{"sha256 not hex", "keys:\n  - {name: a, key: \"sha256:" + strings.Repeat("g", 64) + "\", grants: [operator]}\n", `keys[0] (a): key: after "sha256:" comes the key's SHA-256 in hex, 64 digits`},
		{"sha256 short", "keys:\n  - {name: a, key: \"sha256:" + strings.Repeat("0", 62) + "\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
		{"sha256 long", "keys:\n  - {name: a, key: \"sha256:" + strings.Repeat("0", 66) + "\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
		{"sha256 trailing character", "keys:\n  - {name: a, key: \"sha256:" + sha256Hex("k") + "x\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
		{"sha256 two hashes", "keys:\n  - {name: a, key: \"sha256:" + sha256Hex("k") + sha256Hex("j") + "\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
		{"sha256 a SHA-384", "keys:\n  - {name: a, key: \"sha256:" + strings.Repeat("0", 96) + "\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
		{"sha256 in base64", "keys:\n  - {name: a, key: \"sha256:32zNzby4m9zubSASwUCBzDyGzuOAeLfgF4RQ1pYyOvE=\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
		{"sha256 with shasum's file name", "keys:\n  - {name: a, key: \"sha256:" + sha256Hex("k") + "  -\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
		{"sha256 of a key", "keys:\n  - {name: a, key: \"sha256:sk-" + strings.Repeat("0", 61) + "\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
		{"sha256 of an empty key", "keys:\n  - {name: a, key: \"sha256:" + sha256Hex("") + "\", grants: [operator]}\n", "keys[0] (a): key: is the hash of an empty key or a line ending alone"},
		{"sha256 of an empty key, upper case", "keys:\n  - {name: a, key: \"sha256:" + strings.ToUpper(sha256Hex("")) + "\", grants: [operator]}\n", "is the hash of an empty key"},
		{"sha256 of echo's newline", "keys:\n  - {name: a, key: \"sha256:" + sha256Hex("\n") + "\", grants: [operator]}\n", "is the hash of an empty key or a line ending alone"},
		{"sha256 of a CRLF", "keys:\n  - {name: a, key: \"sha256:" + sha256Hex("\r\n") + "\", grants: [operator]}\n", "is the hash of an empty key or a line ending alone"},
		{"duplicate hash", "keys:\n  - {name: a, key: \"sha256:" + sha256Hex("k") + "\", grants: [operator]}\n  - {name: b, key: \"sha256:" + strings.ToUpper(sha256Hex("k")) + "\", grants: [operator]}\n", `keys[1] (b): key: same key as "a"`},
		{"duplicate key after its hash", "keys:\n  - {name: a, key: \"sha256:" + sha256Hex("k") + "\", grants: [operator]}\n  - {name: b, key: k, grants: [operator]}\n", `keys[1] (b): key: same key as "a"`},
		{"duplicate hash after its key", "keys:\n  - {name: a, key: k, grants: [operator]}\n  - {name: b, key: \"sha256:" + sha256Hex("k") + "\", grants: [operator]}\n", `keys[1] (b): key: same key as "a"`},
		{"duplicate plain: form", "keys:\n  - {name: a, key: k, grants: [operator]}\n  - {name: b, key: \"plain:k\", grants: [operator]}\n", `keys[1] (b): key: same key as "a"`},
		{"unknown role", "roles:\n  - {name: r, grants: [operator]}\nkeys:\n  - {name: a, key: k, roles: [coder]}\n", "keys[0] (a): roles[0]: unknown role, defined roles are: r"},
		{"role without grants", "roles:\n  - {name: coder}\nkeys: []\n", "roles[0] (coder): grants: at least one grant is required"},
		{"role name duplicate", "roles:\n  - {name: r, grants: [operator]}\n  - {name: r, grants: [operator]}\n", `roles[1]: name "r" is used more than once`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseAuthFile([]byte(c.file))
			assert.ErrorContains(t, err, c.want)
		})
	}
}

// A key pasted into the wrong place must not reach the log through the error.
func TestAuth_AuthFileParseErrorsHideValues(t *testing.T) {
	const secret = "sk-secret-value"
	files := map[string]string{
		"scalar roles":    "keys:\n  - {name: a, key: k, roles: sk-secret-value}\n",
		"role reference":  "keys:\n  - {name: a, key: k, roles: [sk-secret-value]}\n",
		"grant name":      "keys:\n  - {name: a, key: k, grants: [sk-secret-value]}\n",
		"grant mapping":   "keys:\n  - {name: a, key: k, grants: [{sk-secret-value: x}]}\n",
		"grant value":     "keys:\n  - {name: a, key: k, grants: [{sk-secret-value: [x]}]}\n",
		"field name":      "keys:\n  - {name: a, sk-secret-value: k, grants: [operator]}\n",
		"top-level field": "sk-secret-value: []\n",
		"invalid name":    "keys:\n  - {name: \"sk-secret-value!\", key: k, grants: [operator]}\n",
		"duplicate field": "keys:\n  - {name: a, key: k, grants: [operator], sk-secret-value: 1, sk-secret-value: 2}\n",
		"syntax error":    "keys:\n  - {name: a, key: 'sk-secret-value\n",
		"unknown prefix":  "keys:\n  - {name: a, key: \"sk-secret-value:x\", grants: [operator]}\n",
		"sha256 value":    "keys:\n  - {name: a, key: \"sha256:sk-secret-value\", grants: [operator]}\n",
		"plain value":     "keys:\n  - {name: a, key: \"plain:sk-secret-value x\", grants: [operator]}\n",
	}
	for name, file := range files {
		t.Run(name, func(t *testing.T) {
			_, err := parseAuthFile([]byte(file))
			require.Error(t, err)
			assert.NotContains(t, err.Error(), secret)
		})
	}
}

// sha256Hex gives key's SHA-256 in hex, as the guide's recipe prints it
// after "sha256:".
func sha256Hex(key string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(key))) }

// recordLogger keeps every message, by level.
type recordLogger struct {
	mu   sync.Mutex
	msgs []string
}

func (l *recordLogger) add(level, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, level+" "+fmt.Sprintf(format, args...))
}
func (l *recordLogger) Debugf(f string, a ...any) { l.add("DEBUG", f, a...) }
func (l *recordLogger) Infof(f string, a ...any)  { l.add("INFO", f, a...) }
func (l *recordLogger) Warnf(f string, a ...any)  { l.add("WARN", f, a...) }

func (l *recordLogger) count(level string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.msgs {
		if strings.HasPrefix(m, level+" ") {
			n++
		}
	}
	return n
}

func authFileRequest(key string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	return r
}

func writeAuthFile(t *testing.T, path, content string) {
	t.Helper()
	// Write then rename, as editors and ConfigMaps do, so each version is a
	// different file even within the file system's time resolution.
	//
	// Windows denies renaming over a file another goroutine still holds open
	// (the hook's reload reader), unlike POSIX. Retry briefly: the reader
	// closes its handle quickly, so a short backoff is enough.
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(content), 0o600))
	for attempt := 0; ; attempt++ {
		err := os.Rename(tmp, path)
		if err == nil {
			return
		}
		if runtime.GOOS != "windows" || attempt >= 20 {
			require.NoError(t, err)
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func newTestAuthFileHook(t *testing.T, content string, log Logger) (*hookAuthFile, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.yaml")
	writeAuthFile(t, path, content)
	a, err := newHookAuthFile(&config.AuthAuthFileSettings{Path: path}, log)
	require.NoError(t, err)
	h := a.(*hookAuthFile)
	h.interval = 0
	h.nextCheck.Store(0)
	return h, path
}

func TestAuth_AuthFile(t *testing.T) {
	h, _ := newTestAuthFileHook(t, testAuthFile, &recordLogger{})

	id := &Identity{}
	d, err := h.Auth(authFileRequest("key-assistant"), id)
	require.NoError(t, err)
	assert.Equal(t, Allow, d)
	assert.Equal(t, CredentialBearer, id.Credential())
	assert.Equal(t, "assistant", id.Subject())
	assert.True(t, id.Grants().Has(grant.Model("qwen-7b")))
	assert.False(t, id.Grants().Has(grant.Operator))

	id = &Identity{}
	d, _ = h.Auth(authFileRequest("key-nope"), id)
	assert.Equal(t, Deny, d)
	assert.Equal(t, "", id.Subject())
	assert.False(t, id.Grants().Has(grant.Model("qwen-7b")))

	d, _ = h.Auth(authFileRequest(""), &Identity{})
	assert.Equal(t, Pass, d)
}

func TestAuth_AuthFileKeyForms(t *testing.T) {
	// flipped returns key's sha256: form with one byte changed, so a
	// comparison that stops short of either end would still match it.
	flipped := func(key string, i int) string {
		d := sha256.Sum256([]byte(key))
		d[(i+len(d))%len(d)] ^= 1
		return fmt.Sprintf("sha256:%x", d)
	}
	file := "keys:\n" +
		"  - {name: hashed, key: sha256:" + sha256Hex("key-hashed") + ", grants: [inference]}\n" +
		"  - {name: upper, key: sha256:" + strings.ToUpper(sha256Hex("key-upper")) + ", grants: [inference]}\n" +
		"  - {name: plain, key: key-plain, grants: [operator]}\n" +
		"  - {name: colon, key: \"plain:abc:def\", grants: [inference]}\n" +
		"  - {name: first, key: " + flipped("key-first", 0) + ", grants: [operator]}\n" +
		"  - {name: last, key: " + flipped("key-last", -1) + ", grants: [operator]}\n"
	h, _ := newTestAuthFileHook(t, file, &recordLogger{})
	decide := func(key string) (Decision, *Identity) {
		id := &Identity{}
		d, err := h.Auth(authFileRequest(key), id)
		require.NoError(t, err)
		return d, id
	}

	d, id := decide("key-hashed")
	assert.Equal(t, Allow, d)
	assert.Equal(t, "hashed", id.Subject())
	assert.True(t, id.Grants().Has(grant.Inference))
	assert.False(t, id.Grants().Has(grant.Operator))

	d, id = decide("key-upper")
	assert.Equal(t, Allow, d, "upper-case hex digits")
	assert.Equal(t, "upper", id.Subject())

	d, id = decide("key-plain")
	assert.Equal(t, Allow, d, "a plain key in the same file")
	assert.Equal(t, "plain", id.Subject())
	assert.True(t, id.Grants().Has(grant.Operator))

	d, id = decide("abc:def")
	assert.Equal(t, Allow, d, "a key with a colon, written as plain:")
	assert.Equal(t, "colon", id.Subject())

	hash := "sha256:" + sha256Hex("key-hashed")
	for _, wrong := range []string{"key-nope", hash, sha256Hex("key-hashed"), "plain:abc:def", "key-first", "key-last"} {
		d, id = decide(wrong)
		assert.Equal(t, Deny, d, wrong)
		assert.Equal(t, "", id.Subject(), wrong)
	}
}

func TestAuth_AuthFileConstructorErrors(t *testing.T) {
	dir := t.TempDir()
	_, err := NewHooks([]config.AuthHook{{
		Use:      config.AuthHookAuthFile,
		Settings: &config.AuthAuthFileSettings{Path: filepath.Join(dir, "missing.yaml")},
	}}, nil)
	assert.ErrorContains(t, err, "auth[0] (authFile): auth file:")

	bad := filepath.Join(dir, "bad.yaml")
	require.NoError(t, os.WriteFile(bad, []byte("keys:\n  - {name: a, key: k}\n"), 0o600))
	_, err = NewHooks([]config.AuthHook{{
		Use:      config.AuthHookAuthFile,
		Settings: &config.AuthAuthFileSettings{Path: bad},
	}}, nil)
	assert.ErrorContains(t, err, "no grants")
}

func TestAuth_AuthFileReload(t *testing.T) {
	log := &recordLogger{}
	h, path := newTestAuthFileHook(t, testAuthFile, log)
	decide := func(key string) Decision {
		d, err := h.Auth(authFileRequest(key), &Identity{})
		require.NoError(t, err)
		return d
	}
	require.Equal(t, Allow, decide("key-ci"))

	t.Run("a removed key is refused and an added one allowed", func(t *testing.T) {
		writeAuthFile(t, path, "keys:\n  - {name: new, key: key-new, grants: [operator]}\n")
		assert.Equal(t, Deny, decide("key-ci"))
		assert.Equal(t, Allow, decide("key-new"))
	})

	t.Run("an invalid file refuses every key and warns once", func(t *testing.T) {
		writeAuthFile(t, path, "keys:\n  - {name: new, key: key-new}\n")
		assert.Equal(t, Deny, decide("key-new"))
		assert.Equal(t, Deny, decide("key-new"))
		assert.Equal(t, Pass, decide(""), "no key still passes")
		assert.Equal(t, 1, log.count("WARN"))
	})

	t.Run("fixing the file restores access", func(t *testing.T) {
		writeAuthFile(t, path, "keys:\n  - {name: new, key: key-new, grants: [operator]}\n")
		assert.Equal(t, Allow, decide("key-new"))
	})

	t.Run("a missing file refuses every key", func(t *testing.T) {
		require.NoError(t, os.Remove(path))
		assert.Equal(t, Deny, decide("key-new"))
		assert.Equal(t, 2, log.count("WARN"))
		writeAuthFile(t, path, "keys:\n  - {name: new, key: key-new, grants: [operator]}\n")
		assert.Equal(t, Allow, decide("key-new"))
	})
}

func TestAuth_AuthFileSeesEditsThatKeepSizeAndTime(t *testing.T) {
	h, path := newTestAuthFileHook(t, "keys:\n  - {name: a, key: key-old, grants: [operator]}\n", &recordLogger{})
	info, err := os.Stat(path)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path, []byte("keys:\n  - {name: a, key: key-new, grants: [operator]}\n"), 0o600))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))

	d, _ := h.Auth(authFileRequest("key-old"), &Identity{})
	assert.Equal(t, Deny, d)
	d, _ = h.Auth(authFileRequest("key-new"), &Identity{})
	assert.Equal(t, Allow, d)
}

func TestAuth_AuthFileChecksAtMostEveryInterval(t *testing.T) {
	h, path := newTestAuthFileHook(t, testAuthFile, &recordLogger{})
	h.interval = authFileCheckInterval
	h.nextCheck.Store(h.now().Add(h.interval).UnixNano())

	writeAuthFile(t, path, "keys: []\n")
	d, _ := h.Auth(authFileRequest("key-ci"), &Identity{})
	assert.Equal(t, Allow, d, "the change isn't seen before the next check")

	h.nextCheck.Store(0)
	d, _ = h.Auth(authFileRequest("key-ci"), &Identity{})
	assert.Equal(t, Deny, d)
}

func TestAuth_AuthFileConcurrentReload(t *testing.T) {
	h, path := newTestAuthFileHook(t, testAuthFile, &recordLogger{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				id := &Identity{}
				if d, _ := h.Auth(authFileRequest("key-ci"), id); d == Allow {
					assert.Equal(t, "ci", id.Subject())
				}
			}
		}()
	}
	for i := 0; i < 20; i++ {
		content := testAuthFile
		if i%2 == 1 {
			content = "keys: []\n"
		}
		writeAuthFile(t, path, content)
	}
	wg.Wait()
}
