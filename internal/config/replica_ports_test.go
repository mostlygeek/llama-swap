package config

import (
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func replicaCommandPort(t *testing.T, cmd string) int {
	t.Helper()
	args, err := SanitizeCommand(cmd)
	require.NoError(t, err)
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--port":
			require.Less(t, i+1, len(args))
			port, err := strconv.Atoi(args[i+1])
			require.NoError(t, err)
			return port
		case strings.HasPrefix(args[i], "--port="):
			port, err := strconv.Atoi(strings.TrimPrefix(args[i], "--port="))
			require.NoError(t, err)
			return port
		}
	}
	t.Fatalf("no --port in %q", cmd)
	return 0
}

func replicaProxyPort(t *testing.T, proxy string) int {
	t.Helper()
	u, err := url.Parse(proxy)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	return port
}

func replicaSnapshot(t *testing.T, models map[string]ModelConfig) string {
	t.Helper()
	data, err := yaml.Marshal(models)
	require.NoError(t, err)
	return string(data)
}

func assertReplicaRoundTrip(t *testing.T, source, replica ModelConfig) {
	t.Helper()
	srcArgs, err := source.SanitizedCommand()
	require.NoError(t, err)
	repArgs, err := replica.SanitizedCommand()
	require.NoError(t, err)
	require.Len(t, repArgs, len(srcArgs))

	portSeen := false
	for i := 0; i < len(srcArgs); i++ {
		switch {
		case srcArgs[i] == "--port":
			portSeen = true
			require.Less(t, i+1, len(repArgs))
			assert.NotEqual(t, srcArgs[i+1], repArgs[i+1])
			i++
		case strings.HasPrefix(srcArgs[i], "--port="):
			portSeen = true
			assert.True(t, strings.HasPrefix(repArgs[i], "--port="))
			assert.NotEqual(t, srcArgs[i], repArgs[i])
		default:
			assert.Equal(t, srcArgs[i], repArgs[i])
		}
	}
	assert.True(t, portSeen, "source command has no --port")
}

func TestConfig_ReplicaCommands_TwoEnabled(t *testing.T) {
	models := map[string]ModelConfig{
		"alpha": {Cmd: "llama-server --port 5801 -m /models/alpha.gguf", Proxy: "http://localhost:5801"},
		"beta":  {Cmd: "llama-server --port 5800 -m /models/beta.gguf", Proxy: "http://127.0.0.1:5800"},
	}
	before := replicaSnapshot(t, models)

	got, err := ReplicaCommands(models, []string{"beta", "alpha"}, 5800)
	require.NoError(t, err)
	require.Len(t, got, 2)

	assert.Equal(t, before, replicaSnapshot(t, models), "source models must not be mutated")
	assert.Equal(t, 5802, replicaCommandPort(t, got["alpha"].Cmd))
	assert.Equal(t, 5802, replicaProxyPort(t, got["alpha"].Proxy))
	assert.Equal(t, 5803, replicaCommandPort(t, got["beta"].Cmd))
	assert.Equal(t, 5803, replicaProxyPort(t, got["beta"].Proxy))

	alphaReplica := got["alpha"]
	args, err := alphaReplica.SanitizedCommand()
	require.NoError(t, err)
	assert.Contains(t, args, "/models/alpha.gguf")
	assertReplicaRoundTrip(t, models["alpha"], got["alpha"])
	assertReplicaRoundTrip(t, models["beta"], got["beta"])
}

func TestConfig_ReplicaCommands_UnrelatedLegacyReservesPorts(t *testing.T) {
	models := map[string]ModelConfig{
		"enabled":            {Cmd: "llama-server --port 5800 -m /models/enabled.gguf", Proxy: "http://localhost:5800"},
		"legacy-proxy":       {Cmd: "some-wrapper --port 9999", Proxy: "http://localhost:5801"},
		"legacy-cmd":         {Cmd: "llama-server --port 5803", Proxy: "http://localhost:5900"},
		"legacy-env":         {Cmd: "llama-server --port 5804", Proxy: "http://localhost:5901", Env: []string{"LLAMA_ARG_PORT=5805"}},
		"legacy-unparseable": {Cmd: "", Proxy: "http://localhost:5806"},
	}

	got, err := ReplicaCommands(models, []string{"enabled"}, 5800)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 5802, replicaCommandPort(t, got["enabled"].Cmd))
	assert.Equal(t, 5802, replicaProxyPort(t, got["enabled"].Proxy))
}

func TestConfig_ReplicaCommands_SkipsCollisions(t *testing.T) {
	models := map[string]ModelConfig{
		"a":       {Cmd: "llama-server --port 6000", Proxy: "http://localhost:6000"},
		"b":       {Cmd: "llama-server --port=6004", Proxy: "http://localhost:6004"},
		"c":       {Cmd: "llama-server --port 6001", Proxy: "http://localhost:6001"},
		"legacy":  {Cmd: "llama-server --port 6002", Proxy: "http://localhost:6003"},
		"legacy2": {Cmd: "llama-server --port 6005", Proxy: "http://localhost:6005"},
	}

	got, err := ReplicaCommands(models, []string{"c", "a", "b"}, 6000)
	require.NoError(t, err)
	assert.Equal(t, 6006, replicaCommandPort(t, got["a"].Cmd))
	assert.Equal(t, 6007, replicaCommandPort(t, got["b"].Cmd))
	assert.Equal(t, 6008, replicaCommandPort(t, got["c"].Cmd))

	seen := map[int]bool{}
	for id, replica := range got {
		port := replicaCommandPort(t, replica.Cmd)
		assert.False(t, seen[port], "%s reused port %d", id, port)
		seen[port] = true
		assert.Equal(t, port, replicaProxyPort(t, replica.Proxy))
	}
}

func TestConfig_ReplicaCommands_Deterministic(t *testing.T) {
	models := map[string]ModelConfig{
		"a":      {Cmd: "llama-server --port 7000", Proxy: "http://localhost:7000"},
		"b":      {Cmd: "llama-server --port 7001", Proxy: "http://localhost:7001"},
		"c":      {Cmd: "llama-server --port 7003", Proxy: "http://localhost:7003"},
		"legacy": {Cmd: "llama-server --port 7002", Proxy: "http://localhost:7004"},
	}

	first, err := ReplicaCommands(models, []string{"c", "a", "b"}, 7000)
	require.NoError(t, err)
	for i := 0; i < 25; i++ {
		got, err := ReplicaCommands(models, []string{"b", "c", "a"}, 7000)
		require.NoError(t, err)
		assert.Equal(t, first, got)
	}
	assert.Equal(t, 7005, replicaCommandPort(t, first["a"].Cmd))
	assert.Equal(t, 7006, replicaCommandPort(t, first["b"].Cmd))
	assert.Equal(t, 7007, replicaCommandPort(t, first["c"].Cmd))
}

func TestConfig_ReplicaCommands_StartPortAvailable(t *testing.T) {
	models := map[string]ModelConfig{
		"m": {Cmd: "llama-server --port 5800", Proxy: "http://localhost:5800"},
	}

	got, err := ReplicaCommands(models, []string{"m"}, 5802)
	require.NoError(t, err)
	assert.Equal(t, 5802, replicaCommandPort(t, got["m"].Cmd))
	assert.Equal(t, 5802, replicaProxyPort(t, got["m"].Proxy))
}

func TestConfig_ReplicaCommands_NoEnabled(t *testing.T) {
	got, err := ReplicaCommands(nil, nil, 5800)
	require.NoError(t, err)
	assert.NotNil(t, got)
	assert.Empty(t, got)
}

func TestConfig_ReplicaCommands_EqualsPortForm(t *testing.T) {
	models := map[string]ModelConfig{
		"m": {Cmd: "llama-server --port=5800 -m /models/m.gguf", Proxy: "http://localhost:5800"},
	}

	got, err := ReplicaCommands(models, []string{"m"}, 5800)
	require.NoError(t, err)
	replica := got["m"]
	args, err := replica.SanitizedCommand()
	require.NoError(t, err)
	assert.Equal(t, []string{"llama-server", "--port=5801", "-m", "/models/m.gguf"}, args)
}

func TestConfig_ReplicaCommands_PreservesArguments(t *testing.T) {
	models := map[string]ModelConfig{
		"m": {
			Cmd:   `llama-server -m "/models/my model.gguf" --port 5800 --alias "it's mine" --chat-template-file "/tmp/a b.chat" --no-webui`,
			Proxy: "http://localhost:5800",
		},
	}

	got, err := ReplicaCommands(models, []string{"m"}, 5800)
	require.NoError(t, err)
	replica := got["m"]
	args, err := replica.SanitizedCommand()
	require.NoError(t, err)
	assert.Equal(t, []string{
		"llama-server",
		"-m", "/models/my model.gguf",
		"--port", "5801",
		"--alias", "it's mine",
		"--chat-template-file", "/tmp/a b.chat",
		"--no-webui",
	}, args)
}

func TestConfig_ReplicaCommands_ExecutableBasename(t *testing.T) {
	tests := []struct {
		executable string
		ok         bool
	}{
		{executable: "llama-server", ok: true},
		{executable: "/usr/local/bin/llama-server", ok: true},
		{executable: "llama-server.exe", ok: true},
		{executable: "LLAMA-SERVER", ok: true},
		{executable: "llama-server.sh", ok: false},
		{executable: "my-llama-server-wrapper", ok: false},
		{executable: "llama-server-extra", ok: false},
		{executable: "notllama-serverx", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.executable, func(t *testing.T) {
			models := map[string]ModelConfig{
				"m": {Cmd: tt.executable + " --port 5800", Proxy: "http://localhost:5800"},
			}
			got, err := ReplicaCommands(models, []string{"m"}, 5800)
			if !tt.ok {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "direct llama-server")
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 5801, replicaCommandPort(t, got["m"].Cmd))
		})
	}
}

func TestConfig_ReplicaCommands_SafeCmdStop(t *testing.T) {
	for _, cmdStop := range []string{
		"kill ${PID}",
		"kill -TERM ${PID}",
		"kill -9 ${PID}",
		"kill --SIGKILL ${PID}",
		"kill -s TERM ${PID}",
		"taskkill /f /t /pid ${PID}",
		"taskkill /PID ${PID}",
		"TASKKILL /F /PID ${PID}",
	} {
		t.Run(cmdStop, func(t *testing.T) {
			models := map[string]ModelConfig{
				"m": {Cmd: "llama-server --port 5800", Proxy: "http://localhost:5800", CmdStop: cmdStop},
			}
			got, err := ReplicaCommands(models, []string{"m"}, 5800)
			require.NoError(t, err)
			assert.Equal(t, cmdStop, got["m"].CmdStop)
		})
	}
}

func TestConfig_ReplicaCommands_PreservesOtherFields(t *testing.T) {
	source := ModelConfig{
		Cmd:              "llama-server --port 5800",
		Proxy:            "http://localhost:5800",
		CmdStop:          "kill -TERM ${PID}",
		Aliases:          []string{"alias"},
		Env:              []string{"FOO=bar"},
		CheckEndpoint:    "/health",
		UnloadAfter:      60,
		Unlisted:         true,
		UseModelName:     "m",
		Name:             "Model",
		Description:      "desc",
		ConcurrencyLimit: 2,
	}

	got, err := ReplicaCommands(map[string]ModelConfig{"m": source}, []string{"m"}, 5800)
	require.NoError(t, err)
	replica := got["m"]
	assert.Equal(t, source.CmdStop, replica.CmdStop)
	assert.Equal(t, source.Aliases, replica.Aliases)
	assert.Equal(t, source.Env, replica.Env)
	assert.Equal(t, source.CheckEndpoint, replica.CheckEndpoint)
	assert.Equal(t, source.UnloadAfter, replica.UnloadAfter)
	assert.Equal(t, source.Unlisted, replica.Unlisted)
	assert.Equal(t, source.UseModelName, replica.UseModelName)
	assert.Equal(t, source.Name, replica.Name)
	assert.Equal(t, source.Description, replica.Description)
	assert.Equal(t, source.ConcurrencyLimit, replica.ConcurrencyLimit)
}

func TestConfig_ReplicaCommands_Errors(t *testing.T) {
	valid := func() ModelConfig {
		return ModelConfig{Cmd: "llama-server --port 5800 -m /models/m.gguf", Proxy: "http://localhost:5800"}
	}
	single := func(model ModelConfig) map[string]ModelConfig {
		return map[string]ModelConfig{"m": model}
	}

	tests := []struct {
		name      string
		models    map[string]ModelConfig
		enabled   []string
		startPort int
		wantErr   string
	}{
		{
			name:      "unknown model",
			models:    single(valid()),
			enabled:   []string{"missing"},
			startPort: 5800,
			wantErr:   "not configured",
		},
		{
			name:      "duplicate enabled",
			models:    single(valid()),
			enabled:   []string{"m", "m"},
			startPort: 5800,
			wantErr:   "more than once",
		},
		{
			name:      "not llama-server",
			models:    single(ModelConfig{Cmd: "python serve.py --port 5800", Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "direct llama-server",
		},
		{
			name:      "wrapper substring",
			models:    single(ModelConfig{Cmd: "my-llama-server-wrapper --port 5800", Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "direct llama-server",
		},
		{
			name:      "empty cmd",
			models:    single(ModelConfig{Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "parseable cmd",
		},
		{
			name:      "comment only cmd",
			models:    single(ModelConfig{Cmd: "# nothing to run", Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "parseable cmd",
		},
		{
			name:      "missing port",
			models:    single(ModelConfig{Cmd: "llama-server -m /models/m.gguf", Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "exactly one explicit --port, found 0",
		},
		{
			name:      "two ports",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800 --port 5800", Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "exactly one explicit --port, found 2",
		},
		{
			name:      "mixed port forms",
			models:    single(ModelConfig{Cmd: "llama-server --port=5800 --port 5800", Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "exactly one explicit --port, found 2",
		},
		{
			name:      "port missing value",
			models:    single(ModelConfig{Cmd: "llama-server --port", Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "missing its value",
		},
		{
			name:      "port not a number",
			models:    single(ModelConfig{Cmd: "llama-server --port http", Proxy: "http://localhost:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "invalid --port",
		},
		{
			name:      "port zero",
			models:    single(ModelConfig{Cmd: "llama-server --port 0", Proxy: "http://localhost:0"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "invalid --port",
		},
		{
			name:      "port out of range",
			models:    single(ModelConfig{Cmd: "llama-server --port 70000", Proxy: "http://localhost:70000"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "invalid --port",
		},
		{
			name:      "proxy missing port",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://localhost"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "does not listen on --port",
		},
		{
			name:      "proxy port mismatch",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://localhost:5801"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "does not listen on --port",
		},
		{
			name:      "proxy not loopback",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://192.168.1.5:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "loopback proxy",
		},
		{
			name:      "proxy missing host",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://:5800"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "loopback proxy",
		},
		{
			name:      "proxy invalid",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://[::1"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "invalid proxy URL",
		},
		{
			name:      "env port override",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://localhost:5800", Env: []string{"LLAMA_ARG_PORT=5800"}}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "overrides the replica port",
		},
		{
			name:      "env port override case insensitive",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://localhost:5800", Env: []string{"llama_arg_port=5800"}}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "overrides the replica port",
		},
		{
			name:      "cmdStop without pid",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://localhost:5800", CmdStop: "pkill -f llama-server"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "PID-only",
		},
		{
			name:      "cmdStop with pid but kills by name",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://localhost:5800", CmdStop: "killall llama-server # ${PID}"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "PID-only",
		},
		{
			name:      "cmdStop references port",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://localhost:5800", CmdStop: "kill -TERM ${PID} $(lsof -ti tcp:5800)"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "PID-only",
		},
		{
			name:      "cmdStop wraps another shell",
			models:    single(ModelConfig{Cmd: "llama-server --port 5800", Proxy: "http://localhost:5800", CmdStop: "sh -c 'kill ${PID}'"}),
			enabled:   []string{"m"},
			startPort: 5800,
			wantErr:   "PID-only",
		},
		{
			name:      "start port zero",
			models:    single(valid()),
			enabled:   []string{"m"},
			startPort: 0,
			wantErr:   "outside 1-65535",
		},
		{
			name:      "start port out of range",
			models:    single(valid()),
			enabled:   []string{"m"},
			startPort: 70000,
			wantErr:   "outside 1-65535",
		},
		{
			name: "allocation overflow",
			models: map[string]ModelConfig{
				"m":      {Cmd: "llama-server --port 65534", Proxy: "http://localhost:65534"},
				"legacy": {Cmd: "llama-server --port 65535", Proxy: "http://localhost:65535"},
			},
			enabled:   []string{"m"},
			startPort: 65535,
			wantErr:   "no free replica port",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReplicaCommands(tt.models, tt.enabled, tt.startPort)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Nil(t, got)
		})
	}
}

func TestConfig_PlacementReplicaCommandsPreflight(t *testing.T) {
	models := map[string]ModelConfig{"m": {
		Cmd: "python serve.py", Proxy: "http://localhost:5800",
		Placement: &ModelPlacement{MaxReplicas: 2},
	}}
	if _, err := PlacementReplicaCommands(models, 5801); err == nil {
		t.Fatal("invalid replica command passed placement startup preflight")
	}
}
