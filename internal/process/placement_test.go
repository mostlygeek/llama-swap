package process

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

func placedFakeModel(t *testing.T, extraCmd string) (config.ModelConfig, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake llama-server uses a POSIX shell")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "argv.txt")
	envFile := filepath.Join(dir, "env.txt")
	bin := filepath.Join(dir, "llama-server")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nenv | grep -E '^(CUDA_VISIBLE_DEVICES|FOO|LLAMA_ARG_N_GPU_LAYERS)=' > %q\nwhile :; do sleep 1; done\n", argsFile, envFile)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile fake llama-server: %v", err)
	}
	conf := config.ModelConfig{
		Cmd:           fmt.Sprintf("%q %s", bin, extraCmd),
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	}
	return conf, argsFile, envFile
}

func waitForPlacedFile(t *testing.T, path string) []byte {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			return b
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
	return nil
}

func placedArgv(t *testing.T, path string) []string {
	t.Helper()
	return strings.Split(strings.TrimSpace(string(waitForPlacedFile(t, path))), "\n")
}

func assertArgvContains(t *testing.T, argv []string, want string) {
	t.Helper()
	for _, arg := range argv {
		if arg == want {
			return
		}
	}
	t.Fatalf("argv %q does not contain %q", argv, want)
}

func assertArgvMissing(t *testing.T, argv []string, unwanted string) {
	t.Helper()
	for _, arg := range argv {
		if arg == unwanted {
			t.Fatalf("argv %q unexpectedly contains %q", argv, unwanted)
		}
	}
}

func assertArgvValue(t *testing.T, argv []string, flag, want string) {
	t.Helper()
	for i, arg := range argv {
		if arg == flag {
			if i+1 >= len(argv) {
				t.Fatalf("argv %q has %q without a value", argv, flag)
			}
			if argv[i+1] != want {
				t.Fatalf("argv %q: %q value = %q, want %q", argv, flag, argv[i+1], want)
			}
			return
		}
	}
	t.Fatalf("argv %q does not contain %q", argv, flag)
}

func TestProcessPlacement_ValidateGPUCommand(t *testing.T) {
	cases := []struct {
		name    string
		cmd     string
		env     []string
		wantErr bool
	}{
		{name: "direct binary", cmd: "llama-server -m model.gguf"},
		{name: "direct binary with safe env", cmd: "/opt/bin/llama-server -m model.gguf -c 4096", env: []string{"FOO=bar"}},
		{name: "llama arg ctx size env", cmd: "llama-server", env: []string{"LLAMA_ARG_CTX_SIZE=4096"}, wantErr: true},
		{name: "shell wrapper", cmd: "/bin/sh -c llama-server", wantErr: true},
		{name: "env prefix", cmd: "env FOO=1 llama-server", wantErr: true},
		{name: "long gpu layers partial", cmd: "llama-server --gpu-layers 20", wantErr: true},
		{name: "accepted ngl", cmd: "llama-server -ngl 99"},
		{name: "accepted gpu layers all", cmd: "llama-server --gpu-layers=all"},
		{name: "accepted gpu layers auto", cmd: "llama-server --n-gpu-layers auto"},
		{name: "reject ngl partial", cmd: "llama-server -ngl 98", wantErr: true},
		{name: "accepted ot cuda", cmd: `llama-server -ot '^token_embd[.]weight$=CUDA0'`},
		{name: "reject ot cpu", cmd: `llama-server -ot '^token_embd[.]weight$=CPU'`, wantErr: true},
		{name: "non llama sd", cmd: "sd-server"},
		{name: "non llama env ace", cmd: "env FOO=bar ace-server"},
		{name: "non llama cannot override visible devices", cmd: "env CUDA_VISIBLE_DEVICES=0 ace-server", wantErr: true},
		{name: "short gpu layers equals", cmd: "llama-server -ngl=20", wantErr: true},
		{name: "underscore gpu layers", cmd: "llama-server --gpu_layers 20", wantErr: true},
		{name: "underscore n gpu layers equals", cmd: "llama-server --n_gpu_layers=20", wantErr: true},
		{name: "split mode", cmd: "llama-server --split-mode row", wantErr: true},
		{name: "split mode layer without configured split", cmd: "llama-server --split-mode layer", wantErr: true},
		{name: "split mode short equals", cmd: "llama-server -sm=layer", wantErr: true},
		{name: "tensor split alias", cmd: "llama-server -ts 0.5,0.5", wantErr: true},
		{name: "main gpu underscore", cmd: "llama-server --main_gpu 0", wantErr: true},
		{name: "device", cmd: "llama-server --device CUDA0", wantErr: true},
		{name: "device short", cmd: "llama-server -dev CUDA0", wantErr: true},
		{name: "fit", cmd: "llama-server --fit on", wantErr: true},
		{name: "cpu", cmd: "llama-server --cpu", wantErr: true},
		{name: "n cpu moe", cmd: "llama-server --n-cpu-moe 8", wantErr: true},
		{name: "cpu moe", cmd: "llama-server --cpu-moe", wantErr: true},
		{name: "cpu moe short", cmd: "llama-server -cmoe", wantErr: true},
		{name: "override tensor", cmd: "llama-server --override-tensor CUDA0=fp16", wantErr: true},
		{name: "visible devices env", cmd: "llama-server", env: []string{"CUDA_VISIBLE_DEVICES=0"}, wantErr: true},
		{name: "hip visible devices env", cmd: "llama-server", env: []string{"HIP_VISIBLE_DEVICES=1"}, wantErr: true},
		{name: "cuda device order env", cmd: "llama-server", env: []string{"CUDA_DEVICE_ORDER=PCI_BUS_ID"}, wantErr: true},
		{name: "llama arg gpu layers env", cmd: "llama-server", env: []string{"LLAMA_ARG_N_GPU_LAYERS=9"}, wantErr: true},
		{name: "llama arg device env", cmd: "llama-server", env: []string{"LLAMA_ARG_DEVICE=CUDA0"}, wantErr: true},
		{name: "llama arg tensor split env", cmd: "llama-server", env: []string{"LLAMA_ARG_TENSOR_SPLIT=0.5,0.5"}, wantErr: true},
		{name: "llama arg kv offload env", cmd: "llama-server", env: []string{"LLAMA_ARG_KV_OFFLOAD"}, wantErr: true},
		{name: "llama arg moe cache mib env", cmd: "llama-server", env: []string{"LLAMA_ARG_MOE_CACHE_MIB"}, wantErr: true},
		{name: "llama arg op offload env", cmd: "llama-server", env: []string{"LLAMA_ARG_OP_OFFLOAD"}, wantErr: true},
		{name: "llama arg ctx size env", cmd: "llama-server", env: []string{"LLAMA_ARG_CTX_SIZE=4096"}, wantErr: true},
		{name: "llama arg draft env", cmd: "llama-server", env: []string{"LLAMA_ARG_DRAFT=1"}, wantErr: true},
		{name: "llama arg moe cache env", cmd: "llama-server", env: []string{"LLAMA_ARG_MOE_CACHE=256"}, wantErr: true},
		{name: "no-cpu-ffn cmd", cmd: "llama-server -ncffn 8", wantErr: true},
		{name: "no-cpu-ffn short", cmd: "llama-server -no-cpu-ffn", wantErr: true},
		{name: "n-cpu-ffn cmd", cmd: "llama-server --n-cpu-ffn 8", wantErr: true},
		{name: "n-cpu-ffn short", cmd: "llama-server -n-cpu-ffn", wantErr: true},
		{name: "spec-cmd", cmd: "llama-server --spec-something", wantErr: true},
		{name: "draft mtp separated", cmd: "llama-server --spec-type draft-mtp --spec-draft-n-max 4"},
		{name: "draft mtp equals", cmd: "llama-server --spec-type=draft-mtp --spec-draft-n-max=4"},
		{name: "draft mtp mixed forms", cmd: "llama-server --spec-type draft-mtp --spec-draft-n-max=4"},
		{name: "other spec type", cmd: "llama-server --spec-type draft-model", wantErr: true},
		{name: "mtp missing type value", cmd: "llama-server --spec-type", wantErr: true},
		{name: "mtp missing n max value", cmd: "llama-server --spec-type=draft-mtp --spec-draft-n-max", wantErr: true},
		{name: "mtp invalid n max", cmd: "llama-server --spec-type=draft-mtp --spec-draft-n-max=zero", wantErr: true},
		{name: "md flag", cmd: "llama-server -md", wantErr: true},
		{name: "draft-model flag", cmd: "llama-server --draft-model", wantErr: true},
		{name: "model-draft flag", cmd: "llama-server --model-draft", wantErr: true},
		{name: "mmproj flag", cmd: "llama-server --mmproj", wantErr: true},
		{name: "no-mmproj-offload flag", cmd: "llama-server --no-mmproj-offload", wantErr: true},
		{name: "cpu-moe cmd", cmd: "llama-server --cpu-moe", wantErr: true},
		{name: "cpu-moe short", cmd: "llama-server -cmoe", wantErr: true},
		{name: "ncmoe cmd", cmd: "llama-server --n-cpu-moe 8", wantErr: true},
		{name: "ncmoe short", cmd: "llama-server -ncmoe", wantErr: true},
		{name: "no-kv-offload cmd", cmd: "llama-server --no-kv-offload", wantErr: true},
		{name: "no-kv-offload short", cmd: "llama-server -nkvo", wantErr: true},
		{name: "kv-offload cmd", cmd: "llama-server --kv-offload", wantErr: true},
		{name: "kvo short", cmd: "llama-server -kvo", wantErr: true},
		{name: "no-op-offload cmd", cmd: "llama-server --no-op-offload", wantErr: true},
		{name: "no-op-offload short", cmd: "llama-server -opo", wantErr: true},
		{name: "op-offload cmd", cmd: "llama-server --op-offload", wantErr: true},
		{name: "moe-cache-mib cmd", cmd: "llama-server --moe-cache-mib 256", wantErr: true},
		{name: "moe-cache-limit cmd", cmd: "llama-server --moe-cache-limit 512", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGPUCommand(config.ModelConfig{Cmd: tc.cmd, Env: tc.env})
			if tc.wantErr && err == nil {
				t.Fatal("ValidateGPUCommand returned nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateGPUCommand: %v", err)
			}
		})
	}
}

func TestProcessPlacement_ValidateManualSplitMode(t *testing.T) {
	for _, mode := range []string{"layer", "tensor"} {
		model := config.ModelConfig{Cmd: "llama-server --split-mode " + mode}
		if err := ValidateGPUCommand(model); err == nil {
			t.Fatalf("ValidateGPUCommand(%q) unexpectedly succeeded without splitMiB", mode)
		}
		model.Placement = &config.ModelPlacement{SplitMiB: map[string]int64{"GPU-00000000-0000-0000-0000-000000000001": 1, "GPU-00000000-0000-0000-0000-000000000002": 1}}
		if err := ValidateGPUCommand(model); err != nil {
			t.Fatalf("ValidateGPUCommand(%q) with splitMiB: %v", mode, err)
		}
	}
}

func TestProcessPlacement_ManualSplitModeUsesLastExpandedFlag(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
macros:
  split-choice: --split-mode tensor
models:
  m:
    cmd: llama-server --split-mode row ${split-choice}
    proxy: http://127.0.0.1:1
`))
	if err != nil {
		t.Fatal(err)
	}
	mode, ok := ManualSplitMode(cfg.Models["m"])
	if !ok || mode != "tensor" {
		t.Fatalf("ManualSplitMode = %q, %v, want tensor, true", mode, ok)
	}
}

func TestProcessPlacement_ManualSplitModeAndMTPFixture(t *testing.T) {
	for _, mode := range []string{"layer", "tensor"} {
		t.Run(mode, func(t *testing.T) {
			conf, argsFile, _ := placedFakeModel(t, "--split-mode "+mode+" -np 2 -c 393216 -ctk q8_0 -ctv q8_0 --spec-type draft-mtp")
			conf.Placement = &config.ModelPlacement{SplitMiB: map[string]int64{"GPU-a": 1, "GPU-b": 1}}
			p := newProcessCommand(t, conf)
			t.Cleanup(func() { _ = p.Stop(testStopTimeout) })
			plan := GPUPlacement{UUIDs: []string{"GPU-a", "GPU-b"}, Bytes: []int64{1 << 30, 2 << 30}}
			ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
			defer cancel()
			if err := p.EnsureReadyPlaced(ctx, testStartTimeout, plan); err != nil {
				t.Fatalf("EnsureReadyPlaced: %v", err)
			}
			argv := placedArgv(t, argsFile)
			assertArgvValue(t, argv, "--split-mode", mode)
			assertArgvValue(t, argv, "-np", "2")
			assertArgvValue(t, argv, "-c", "393216")
			assertArgvValue(t, argv, "-ctk", "q8_0")
			assertArgvValue(t, argv, "-ctv", "q8_0")
			assertArgvValue(t, argv, "--spec-type", "draft-mtp")
		})
	}
	conf, _, _ := placedFakeModel(t, "--split-mode tensor")
	conf.Placement = &config.ModelPlacement{SplitMiB: map[string]int64{"GPU-a": 1, "GPU-b": 1}}
	p := newProcessCommand(t, conf)
	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	if err := p.EnsureReadyPlaced(ctx, testStartTimeout, GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}}); err == nil || !strings.Contains(err.Error(), "at least two GPUs") {
		t.Fatalf("single GPU manual split error = %v", err)
	}
}

func TestProcessPlacement_StripInlineContextFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "long equals",
			args: []string{"llama-server", "--ctx-size=4096", "positional"},
			want: []string{"llama-server", "positional"},
		},
		{
			name: "short equals",
			args: []string{"llama-server", "-c=4096", "positional"},
			want: []string{"llama-server", "positional"},
		},
		{
			name: "short attached",
			args: []string{"llama-server", "-c4096", "positional"},
			want: []string{"llama-server", "positional"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripContextFlags(tt.args); !slices.Equal(got, tt.want) {
				t.Fatalf("stripContextFlags(%q) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

func TestProcessPlacement_InvalidPlans(t *testing.T) {
	conf, argsFile, envFile := placedFakeModel(t, "-m model.gguf")
	p := newProcessCommand(t, conf)
	t.Cleanup(func() { _ = p.Stop(testStopTimeout) })
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	cases := []struct {
		name string
		plan GPUPlacement
	}{
		{name: "no UUIDs", plan: GPUPlacement{Bytes: []int64{1}}},
		{name: "length mismatch", plan: GPUPlacement{UUIDs: []string{"GPU-a", "GPU-b"}, Bytes: []int64{1}}},
		{name: "duplicate UUIDs", plan: GPUPlacement{UUIDs: []string{"GPU-a", "GPU-a"}, Bytes: []int64{1, 1}}},
		{name: "empty UUID", plan: GPUPlacement{UUIDs: []string{""}, Bytes: []int64{1}}},
		{name: "whitespace UUID", plan: GPUPlacement{UUIDs: []string{"GPU-a "}, Bytes: []int64{1}}},
		{name: "comma in UUID", plan: GPUPlacement{UUIDs: []string{"GPU-a,GPU-b"}, Bytes: []int64{1}}},
		{name: "zero bytes", plan: GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{0}}},
		{name: "negative bytes", plan: GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{-1}}},
		{name: "negative context", plan: GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}, Context: -1}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
			defer cancel()
			if err := p.EnsureReadyPlaced(ctx, testStartTimeout, tc.plan); err == nil {
				t.Fatal("EnsureReadyPlaced returned nil for invalid plan")
			}
			if state := p.State(); state != StateStopped {
				t.Fatalf("state = %s, want %s (invalid plan must not start the process)", state, StateStopped)
			}
		})
	}
	// A genuinely pre-cancelled context with an otherwise valid plan must be
	// rejected without starting a child process.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("test setup: context is not pre-cancelled: %v", ctx.Err())
	}
	err := p.EnsureReadyPlaced(ctx, testStartTimeout, GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureReadyPlaced with pre-cancelled context = %v, want context.Canceled", err)
	}
	// Stop settles any start that a regression might have left in flight before
	// checking for the files the fake child writes on launch.
	if stopErr := p.Stop(testStopTimeout); stopErr != nil {
		t.Fatalf("Stop: %v", stopErr)
	}
	if state := p.State(); state != StateStopped {
		t.Fatalf("state = %s, want %s (pre-cancelled plan must not start the process)", state, StateStopped)
	}
	for _, path := range []string{argsFile, envFile} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("pre-cancelled start wrote %s: a process was started", path)
		}
	}
}

func TestProcessPlacement_EnsureReadyPlacedSingleGPU(t *testing.T) {
	conf, argsFile, envFile := placedFakeModel(t, "-m model.gguf -ngl 99 -ot '^token_embd[.]weight$=CUDA0' -c 1024")
	conf.Env = []string{"FOO=bar"}
	t.Setenv("LLAMA_ARG_N_GPU_LAYERS", "7")
	p := newProcessCommand(t, conf)
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	plan := GPUPlacement{
		UUIDs:   []string{"GPU-11111111-1111-1111-1111-111111111111"},
		Bytes:   []int64{20 << 30},
		Context: 4096,
	}
	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	if err := p.EnsureReadyPlaced(ctx, testStartTimeout, plan); err != nil {
		t.Fatalf("EnsureReadyPlaced: %v", err)
	}
	if state := p.State(); state != StateReady {
		t.Fatalf("state = %s, want %s", state, StateReady)
	}

	argv := placedArgv(t, argsFile)
	assertArgvContains(t, argv, "-m")
	assertArgvContains(t, argv, "model.gguf")
	assertArgvValue(t, argv, "--gpu-layers", "all")
	assertArgvValue(t, argv, "--device", "CUDA0")
	assertArgvValue(t, argv, "-ot", "^token_embd[.]weight$=CUDA0")
	assertArgvMissing(t, argv, "-ngl")
	assertArgvMissing(t, argv, "99")
	assertArgvValue(t, argv, "--fit", "off")
	assertArgvValue(t, argv, "--split-mode", "none")
	assertArgvValue(t, argv, "--ctx-size", "4096")
	assertArgvMissing(t, argv, "-c")
	assertArgvMissing(t, argv, "1024")
	assertArgvMissing(t, argv, "--tensor-split")

	env := string(waitForPlacedFile(t, envFile))
	if !strings.Contains(env, "CUDA_VISIBLE_DEVICES=GPU-11111111-1111-1111-1111-111111111111") {
		t.Fatalf("child env does not pin the GPU UUID: %s", env)
	}
	if !strings.Contains(env, "FOO=bar") {
		t.Fatalf("child env dropped the safe configured env: %s", env)
	}
	if strings.Contains(env, "LLAMA_ARG_N_GPU_LAYERS=7") {
		t.Fatalf("child env kept an inherited placement option: %s", env)
	}
}

func TestProcessPlacement_NonLlamaArgumentsRemainUnchanged(t *testing.T) {
	args := []string{"sd-server", "--model", "/models/image.safetensors", "--steps", "30"}
	plan := &GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}}
	got := buildPlacedArgs(args, plan)
	if !slices.Equal(got, args) {
		t.Fatalf("buildPlacedArgs() = %q, want unchanged %q", got, args)
	}
	if err := ValidateGPUCommand(config.ModelConfig{Cmd: "env FOO=bar ace-server --model /models/a.gguf"}); err != nil {
		t.Fatalf("ValidateGPUCommand ace-server: %v", err)
	}
	conf := config.ModelConfig{Cmd: "sd-server --model /models/a.safetensors"}
	p := newProcessCommand(t, conf)
	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	if err := p.EnsureReadyPlaced(ctx, testStartTimeout, GPUPlacement{UUIDs: []string{"GPU-a", "GPU-b"}, Bytes: []int64{1, 1}}); err == nil || !strings.Contains(err.Error(), "one GPU") {
		t.Fatalf("multi-GPU non-llama placement error = %v", err)
	}
	if err := p.EnsureReadyPlaced(ctx, testStartTimeout, GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}, Context: 4096}); err == nil || !strings.Contains(err.Error(), "context overrides are not supported") {
		t.Fatalf("context override non-llama placement error = %v", err)
	}
}

func TestProcessPlacement_RejectsTensorTargetOutsidePlacement(t *testing.T) {
	conf, _, _ := placedFakeModel(t, "-ot '^token_embd[.]weight$=CUDA1'")
	p := newProcessCommand(t, conf)
	t.Cleanup(func() { _ = p.Stop(testStopTimeout) })
	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	err := p.EnsureReadyPlaced(ctx, testStartTimeout, GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}})
	if err == nil || !strings.Contains(err.Error(), "outside the selected GPU placement") {
		t.Fatalf("EnsureReadyPlaced() error = %v, want target outside placement", err)
	}
	if p.State() != StateStopped {
		t.Fatalf("process state = %s, want stopped", p.State())
	}
}

func TestProcessPlacement_EnsureReadyPlacedMultiGPU(t *testing.T) {
	conf, argsFile, envFile := placedFakeModel(t, "-m model.gguf -c 1024")
	p := newProcessCommand(t, conf)
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	plan := GPUPlacement{
		UUIDs: []string{"GPU-a", "GPU-b"},
		Bytes: []int64{1 << 30, 3 << 30},
	}
	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	if err := p.EnsureReadyPlaced(ctx, testStartTimeout, plan); err != nil {
		t.Fatalf("EnsureReadyPlaced: %v", err)
	}

	argv := placedArgv(t, argsFile)
	assertArgvValue(t, argv, "--gpu-layers", "all")
	assertArgvValue(t, argv, "--device", "CUDA0,CUDA1")
	assertArgvValue(t, argv, "--fit", "off")
	assertArgvValue(t, argv, "--split-mode", "layer")
	assertArgvValue(t, argv, "--tensor-split", "1073741824,3221225472")
	assertArgvValue(t, argv, "-c", "1024")
	assertArgvMissing(t, argv, "--ctx-size")

	env := string(waitForPlacedFile(t, envFile))
	if !strings.Contains(env, "CUDA_VISIBLE_DEVICES=GPU-a,GPU-b") {
		t.Fatalf("child env does not pin both GPU UUIDs in launch order: %s", env)
	}
}

func TestProcessPlacement_ReadyReuseRules(t *testing.T) {
	conf, argsFile, envFile := placedFakeModel(t, "-m model.gguf")
	p := newProcessCommand(t, conf)
	t.Cleanup(func() { p.Stop(testStopTimeout) })
	conf2, argsFile2, envFile2 := placedFakeModel(t, "-m model.gguf")
	conf2.Env = []string{"FOO=legacy"}
	p2 := newProcessCommand(t, conf2)
	t.Cleanup(func() { p2.Stop(testStopTimeout) })

	planA := GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{20 << 30}}
	planB := GPUPlacement{UUIDs: []string{"GPU-b"}, Bytes: []int64{20 << 30}}
	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	if err := p.EnsureReadyPlaced(ctx, testStartTimeout, planA); err != nil {
		t.Fatalf("EnsureReadyPlaced(planA): %v", err)
	}
	since := p.Status().ReadySince

	if err := p.EnsureReadyPlaced(ctx, testStartTimeout, planB); err == nil {
		t.Fatal("EnsureReadyPlaced(planB) reused a process placed on a different GPU")
	}
	if got := p.Status().ReadySince; !got.Equal(since) {
		t.Fatalf("ReadySince changed from %v to %v: process was restarted on a mismatch", since, got)
	}
	if env := string(waitForPlacedFile(t, envFile)); !strings.Contains(env, "CUDA_VISIBLE_DEVICES=GPU-a") || strings.Contains(env, "CUDA_VISIBLE_DEVICES=GPU-b") {
		t.Fatalf("mismatch changed the running process env: %s", env)
	}

	if err := p.EnsureReadyPlaced(ctx, testStartTimeout, planA); err != nil {
		t.Fatalf("EnsureReadyPlaced(planA) reuse: %v", err)
	}
	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("legacy EnsureReady on a placed process: %v", err)
	}
	assertArgvValue(t, placedArgv(t, argsFile), "--split-mode", "none")

	if err := p2.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("legacy EnsureReady: %v", err)
	}
	argv2 := placedArgv(t, argsFile2)
	assertArgvContains(t, argv2, "-m")
	assertArgvMissing(t, argv2, "--split-mode")
	env2 := string(waitForPlacedFile(t, envFile2))
	if !strings.Contains(env2, "FOO=legacy") || strings.Contains(env2, "CUDA_VISIBLE_DEVICES=") {
		t.Fatalf("second launch env = %s, want its own FOO=legacy without a placement", env2)
	}
	if err := p2.EnsureReadyPlaced(ctx, testStartTimeout, planA); err == nil {
		t.Fatal("EnsureReadyPlaced reused a process that has no placement")
	}
}

func TestProcessPlacement_FailureAndCancellation(t *testing.T) {
	dir := t.TempDir()
	missingBin := filepath.Join(dir, "llama-server")
	conf := config.ModelConfig{
		Cmd:           fmt.Sprintf("%q -m model.gguf", missingBin),
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	}
	bad := newProcessCommand(t, conf)
	t.Cleanup(func() { bad.Stop(testStopTimeout) })
	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	err := bad.EnsureReadyPlaced(ctx, testStartTimeout, GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}})
	if err == nil || !strings.Contains(err.Error(), "failed to start command") {
		t.Fatalf("EnsureReadyPlaced with missing binary: %v", err)
	}
	if state := bad.State(); state != StateStopped {
		t.Fatalf("state after failed start = %s, want %s", state, StateStopped)
	}

	healthChecked := make(chan struct{})
	var healthOnce sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			healthOnce.Do(func() { close(healthChecked) })
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	conf, _, _ = placedFakeModel(t, "-m model.gguf")
	conf.Proxy = upstream.URL
	conf.CheckEndpoint = "/health"
	conf.HealthCheckTimeout = 30
	p := newProcessCommand(t, conf)
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	startCtx, startCancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- p.EnsureReadyPlaced(startCtx, 30*time.Second, GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}})
	}()
	// Cancel only once the health handler has answered, which proves the child
	// is running and the start is genuinely in progress.
	select {
	case <-healthChecked:
	case <-time.After(testStartTimeout):
		startCancel()
		t.Fatal("health check was never reached; cannot prove the start was in progress")
	}
	startCancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("EnsureReadyPlaced after cancellation = %v, want context.Canceled", err)
		}
	case <-time.After(testReturnTimeout):
		t.Fatal("EnsureReadyPlaced did not return after cancellation")
	}
	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if state := p.State(); state != StateStopped {
		t.Fatalf("state after Stop = %s, want %s", state, StateStopped)
	}
}

func TestProcessPlacement_TensorSplitRatios(t *testing.T) {
	cases := []struct {
		name  string
		bytes []int64
		want  string
	}{
		{name: "basic 3:1 split", bytes: []int64{3, 1}, want: "3,1"},
		{name: "basic 1:1 split", bytes: []int64{1, 1}, want: "1,1"},
		{name: "basic 2:3:5 split", bytes: []int64{2, 3, 5}, want: "2,3,5"},
		{name: "zero total", bytes: []int64{0, 0}, want: "0,0"},
		{name: "mixed zero and positive", bytes: []int64{0, 10, 0}, want: "0,10,0"},
		{name: "single positive", bytes: []int64{100}, want: "100"},
		{name: "large numbers", bytes: []int64{1 << 30, 3 << 30}, want: "1073741824,3221225472"},
		{name: "extreme ratio", bytes: []int64{1, 100}, want: "1,100"},
		{name: "MaxInt64,1 regression", bytes: []int64{9223372036854775807, 1}, want: "9223372036854775807,1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tensorSplitRatios(tc.bytes)
			if got != tc.want {
				t.Errorf("tensorSplitRatios(%v) = %q, want %q", tc.bytes, got, tc.want)
			}
		})
	}
}

func TestProcessPlacement_TTLDisabledForPlacedStarts(t *testing.T) {
	conf, _, _ := placedFakeModel(t, "-m model.gguf")
	conf.UnloadAfter = 1
	conf.UnloadTimeout = 0
	placed := newProcessCommand(t, conf)
	t.Cleanup(func() { placed.Stop(testStopTimeout) })
	legacyConf, _, _ := placedFakeModel(t, "-m model.gguf")
	legacyConf.UnloadAfter = 1
	legacyConf.UnloadTimeout = 0
	legacy := newProcessCommand(t, legacyConf)
	t.Cleanup(func() { legacy.Stop(testStopTimeout) })

	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	if err := placed.EnsureReadyPlaced(ctx, testStartTimeout, GPUPlacement{UUIDs: []string{"GPU-a"}, Bytes: []int64{1}}); err != nil {
		t.Fatalf("EnsureReadyPlaced: %v", err)
	}
	if err := legacy.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	time.Sleep(2500 * time.Millisecond)
	if state := placed.State(); state != StateReady {
		t.Fatalf("placed process state = %s, want %s (TTL must be disabled)", state, StateReady)
	}
	waitForState(t, legacy, StateStopped)
}
