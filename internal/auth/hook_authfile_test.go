package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
      - root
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

	assert.True(t, bag(entries[1]).Has(grant.Operator), "root from role")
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
		{"unknown key field", "keys:\n  - {name: a, key: k, grant: [root]}\n", "line 2: unknown field, valid fields are: name, key, roles, grants"},
		{"wrong type", "keys:\n  - {name: a, key: k, roles: coder}\n", "line 2: cannot unmarshal !!str into []string"},
		{"field twice", "keys:\n  - {name: a, key: k, grants: [root], name: b}\n", "line 2: field already set at line 2"},
		{"syntax error", "keys: [\n", "yaml: line 1:"},
		{"unknown grant", "keys:\n  - {name: a, key: k, grants: [admin]}\n", "line 2: unknown grant, valid grants are:"},
		{"flag with value", "keys:\n  - {name: a, key: k, grants: [{root: yes}]}\n", `grant "root" takes no value`},
		{"typed without value", "keys:\n  - {name: a, key: k, grants: [model]}\n", `grant "model" needs a value`},
		{"empty pattern", "keys:\n  - {name: a, key: k, grants: [{model: \"\"}]}\n", "model pattern cannot be empty"},
		{"grant two entries", "keys:\n  - {name: a, key: k, grants: [{model: a, root: b}]}\n", "a grant is a name"},
		{"grants not a list", "keys:\n  - {name: a, key: k, grants: root}\n", "grants must be a list"},
		{"key name missing", "keys:\n  - {key: k, grants: [root]}\n", "keys[0]: name is required"},
		{"key name characters", "keys:\n  - {name: a b, key: k, grants: [root]}\n", "may only use"},
		{"key name duplicate", "keys:\n  - {name: a, key: k1, grants: [root]}\n  - {name: a, key: k2, grants: [root]}\n", `keys[1]: name "a" is used more than once`},
		{"key missing", "keys:\n  - {name: a, grants: [root]}\n", "keys[0] (a): key: api key cannot be empty"},
		{"key with space", "keys:\n  - {name: a, key: k k, grants: [root]}\n", "cannot contain spaces"},
		{"duplicate key", "keys:\n  - {name: a, key: k, grants: [root]}\n  - {name: b, key: k, grants: [root]}\n", `keys[1] (b): key: same key as "a"`},
		{"no grants", "keys:\n  - {name: a, key: k}\n", "keys[0] (a): no grants"},
		{"unknown role", "roles:\n  - {name: r, grants: [root]}\nkeys:\n  - {name: a, key: k, roles: [coder]}\n", "keys[0] (a): roles[0]: unknown role, defined roles are: r"},
		{"role without grants", "roles:\n  - {name: coder}\nkeys: []\n", "roles[0] (coder): grants: at least one grant is required"},
		{"role name duplicate", "roles:\n  - {name: r, grants: [root]}\n  - {name: r, grants: [root]}\n", `roles[1]: name "r" is used more than once`},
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
		"field name":      "keys:\n  - {name: a, sk-secret-value: k, grants: [root]}\n",
		"top-level field": "sk-secret-value: []\n",
		"invalid name":    "keys:\n  - {name: \"sk-secret-value!\", key: k, grants: [root]}\n",
		"duplicate field": "keys:\n  - {name: a, key: k, grants: [root], sk-secret-value: 1, sk-secret-value: 2}\n",
		"syntax error":    "keys:\n  - {name: a, key: 'sk-secret-value\n",
	}
	for name, file := range files {
		t.Run(name, func(t *testing.T) {
			_, err := parseAuthFile([]byte(file))
			require.Error(t, err)
			assert.NotContains(t, err.Error(), secret)
		})
	}
}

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
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(content), 0o600))
	require.NoError(t, os.Rename(tmp, path))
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
		writeAuthFile(t, path, "keys:\n  - {name: new, key: key-new, grants: [root]}\n")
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
		writeAuthFile(t, path, "keys:\n  - {name: new, key: key-new, grants: [root]}\n")
		assert.Equal(t, Allow, decide("key-new"))
	})

	t.Run("a missing file refuses every key", func(t *testing.T) {
		require.NoError(t, os.Remove(path))
		assert.Equal(t, Deny, decide("key-new"))
		assert.Equal(t, 2, log.count("WARN"))
		writeAuthFile(t, path, "keys:\n  - {name: new, key: key-new, grants: [root]}\n")
		assert.Equal(t, Allow, decide("key-new"))
	})
}

func TestAuth_AuthFileSeesEditsThatKeepSizeAndTime(t *testing.T) {
	h, path := newTestAuthFileHook(t, "keys:\n  - {name: a, key: key-old, grants: [root]}\n", &recordLogger{})
	info, err := os.Stat(path)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path, []byte("keys:\n  - {name: a, key: key-new, grants: [root]}\n"), 0o600))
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
