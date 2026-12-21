package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfig_AuthEffectiveChain(t *testing.T) {
	t.Run("neither set allows everyone", func(t *testing.T) {
		cfg, err := LoadConfigFromReader(strings.NewReader(""))
		require.NoError(t, err)
		assert.Nil(t, cfg.Auth)
		assert.Equal(t, []AuthHook{{Use: AuthHookAllow}}, cfg.EffectiveAuth())
	})

	t.Run("apiKeys becomes an apiKeys hook", func(t *testing.T) {
		cfg, err := LoadConfigFromReader(strings.NewReader(`apiKeys: [k1, k2]`))
		require.NoError(t, err)
		assert.Equal(t, []AuthHook{{
			Use:      AuthHookAPIKeys,
			Settings: &AuthAPIKeysSettings{Keys: []string{"k1", "k2"}},
		}}, cfg.EffectiveAuth())
	})

	t.Run("auth is used as declared", func(t *testing.T) {
		cfg, err := LoadConfigFromReader(strings.NewReader(`
auth:
  - use: apiKeys
    settings:
      keys: [k1]
  - use: apiKeys
    settings:
      keys: [k2]
  - use: allow
`))
		require.NoError(t, err)
		assert.Equal(t, []AuthHook{
			{Use: AuthHookAPIKeys, Settings: &AuthAPIKeysSettings{Keys: []string{"k1"}}},
			{Use: AuthHookAPIKeys, Settings: &AuthAPIKeysSettings{Keys: []string{"k2"}}},
			{Use: AuthHookAllow},
		}, cfg.EffectiveAuth())
	})

	t.Run("anonymous settings are optional", func(t *testing.T) {
		cfg, err := LoadConfigFromReader(strings.NewReader(`
auth:
  - use: anonymous
  - use: anonymous
    settings:
      grants: [inference, {model: small}]
`))
		require.NoError(t, err)
		assert.Empty(t, cfg.Auth[0].Settings.(*AuthAnonymousSettings).Grants)
		assert.Len(t, cfg.Auth[1].Settings.(*AuthAnonymousSettings).Grants, 2)
	})

	t.Run("null auth counts as unset", func(t *testing.T) {
		cfg, err := LoadConfigFromReader(strings.NewReader("auth:\napiKeys: [k1]\n"))
		require.NoError(t, err)
		assert.Equal(t, AuthHookAPIKeys, cfg.EffectiveAuth()[0].Use)
	})
}

func TestConfig_AuthMacrosInSettings(t *testing.T) {
	t.Setenv("TEST_AUTH_KEY", "from-env")
	cfg, err := LoadConfigFromReader(strings.NewReader(`
macros:
  key_prefix: sk-macro
auth:
  - use: apiKeys
    settings:
      keys: ["${env.TEST_AUTH_KEY}", "${key_prefix}-1"]
`))
	require.NoError(t, err)
	assert.Equal(t, []string{"from-env", "sk-macro-1"}, cfg.Auth[0].Settings.(*AuthAPIKeysSettings).Keys)
}

func TestConfig_AuthLoadErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{"both apiKeys and auth", "apiKeys: [k1]\nauth:\n  - use: allow\n", "apiKeys and auth cannot both be set"},
		{"empty list", "auth: []\n", "auth: must list at least one hook"},
		{"unknown hook", "auth:\n  - use: oauth\n", `unknown auth hook "oauth", valid hooks are: allow, anonymous, apiKeys, authFile`},
		{"missing use", "auth:\n  - settings: {keys: [k1]}\n", "auth hook is missing `use`"},
		{"unknown hook key", "auth:\n  - use: allow\n    setting: {}\n", "unknown auth hook key \"setting\""},
		{"not a mapping", "auth:\n  - allow\n", "an auth hook must be a mapping"},
		{"settings on allow", "auth:\n  - use: allow\n    settings: {keys: [k1]}\n", `auth hook "allow" takes no settings`},
		{"unknown settings field", "auth:\n  - use: apiKeys\n    settings: {key: [k1]}\n", "field key not found"},
		{"apiKeys without settings", "auth:\n  - use: apiKeys\n", "auth[0] (apiKeys): settings.keys: at least one key is required"},
		{"apiKeys empty key", "auth:\n  - use: apiKeys\n    settings: {keys: [k1, \"\"]}\n", "auth[0] (apiKeys): settings.keys[1]: api key cannot be empty"},
		{"apiKeys key with space", "auth:\n  - use: apiKeys\n    settings: {keys: [\"a b\"]}\n", "auth[0] (apiKeys): settings.keys[0]: api key cannot contain spaces"},
		{"authFile without settings", "auth:\n  - use: authFile\n", "auth[0] (authFile): settings.path: a path to the auth file is required"},
		{"authFile relative path", "auth:\n  - use: authFile\n    settings: {path: keys.yaml}\n", `auth[0] (authFile): settings.path: "keys.yaml" must be an absolute path`},
		{"authFile unknown setting", "auth:\n  - use: authFile\n    settings: {file: /k.yaml}\n", "field file not found"},
		{"anonymous unknown setting", "auth:\n  - use: anonymous\n    settings: {grant: [inference]}\n", "field grant not found"},
		{"anonymous bad grant", "auth:\n  - use: anonymous\n    settings: {grants: [root]}\n", `grant "root" was removed`},
		{"allow before other hooks", "auth:\n  - use: allow\n  - use: apiKeys\n    settings: {keys: [k1]}\n", "auth[0] (allow): must be the last hook"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadConfigFromReader(strings.NewReader(tt.content))
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestConfig_AuthRedacted(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
auth:
  - use: apiKeys
    settings:
      keys: [plain-secret-value]
`))
	require.NoError(t, err)
	out, found, err := cfg.RedactedYAML("auth")
	require.NoError(t, err)
	require.True(t, found)
	assert.NotContains(t, out, "plain-secret-value")
	assert.Contains(t, out, RedactedPlaceholder)
	assert.Contains(t, out, "use: apiKeys")
}
