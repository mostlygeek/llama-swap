package hw

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func fakeNvidiaSMI(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake nvidia-smi uses a POSIX shell")
	}
	binDir := t.TempDir()
	state := filepath.Join(binDir, "state")
	script := `#!/bin/sh
if [ "$1" != -i ] && echo "$*" | grep -q -- '--query-gpu=uuid'; then
  if [ "$(cat "$NVIDIA_FAKE_STATE")" = fail ]; then
    echo 'Unable to determine the device handle for GPU1: 0000:04:00.0: Unknown Error' >&2
    exit 1
  fi
  printf 'GPU-A\nGPU-B\n'
  exit 0
fi
case "$*" in
  *'GPU-A'*) echo GPU-A; exit 0 ;;
  *'GPU-B'*) if [ "$(cat "$NVIDIA_FAKE_STATE")" = fail ]; then exit 1; fi; echo GPU-B; exit 0 ;;
esac
exit 2
`
	if err := os.WriteFile(state, []byte("fail"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(binDir, "nvidia-smi")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NVIDIA_FAKE_STATE", state)
	return state
}

func TestNvidiaInventory_GlobalFailureCanProbeDevicesIndividually(t *testing.T) {
	state := fakeNvidiaSMI(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := DetectNvidiaGPUUUIDs(ctx); err == nil || !strings.Contains(err.Error(), "Unknown Error") {
		t.Fatalf("global query error = %v, want the simulated Xid 79 inventory failure", err)
	}
	if err := ProbeNvidiaGPUUUID(ctx, "GPU-A"); err != nil {
		t.Fatalf("individual probe for surviving GPU: %v", err)
	}
	if err := ProbeNvidiaGPUUUID(ctx, "GPU-B"); err == nil {
		t.Fatal("individual probe for failed GPU unexpectedly succeeded")
	}
	if err := os.WriteFile(state, []byte("online"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ProbeNvidiaGPUUUID(ctx, "GPU-B"); err != nil {
		t.Fatalf("individual probe after recovery: %v", err)
	}
}

func TestNvidiaPlacement_ProcessAccounting(t *testing.T) {
	gpus, err := parseNvidiaPlacementDevices("GPU-A, 24576, 9000, 512\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := applyNvidiaPlacementProcesses(gpus, "GPU-A, 123, 7000\nGPU-A, 456, 2000\n"); err != nil {
		t.Fatal(err)
	}
	if len(gpus) != 1 || len(gpus[0].Processes) != 2 || gpus[0].Processes[0].PID != 123 || gpus[0].Processes[0].UsedMiB != 7000 {
		t.Fatalf("parsed process accounting = %#v", gpus)
	}
	if err := applyNvidiaPlacementProcesses(gpus, "No running processes found.\n"); err != nil {
		t.Fatalf("empty process table: %v", err)
	}
}

func TestNvidiaPlacement_SharedMemoryDeviceWithoutMetrics(t *testing.T) {
	gpus, err := parseNvidiaPlacementDevices("GPU-A, [N/A], [N/A], [N/A]\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(gpus) != 1 || !gpus[0].MemoryUnavailable {
		t.Fatalf("shared-memory placement device = %#v", gpus)
	}
	if _, err := parseNvidiaPlacementDevices("GPU-A, unknown, 9000, 512\n"); err == nil {
		t.Fatal("unsupported memory field unexpectedly accepted")
	}
}

func TestNvidiaPlacementFor_SlowGPUDoesNotExhaustSiblingDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake nvidia-smi uses a POSIX shell")
	}
	binDir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *"-i GPU-A --query-gpu="*) exec sleep 2 ;;
  *"-i GPU-B --query-gpu="*) printf 'GPU-B, 24576, 1000, 512\n' ;;
  *"-i GPU-B --query-compute-apps="*) printf 'No running processes found.\n' ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "nvidia-smi"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	gpus, err := QueryNvidiaPlacementFor(ctx, []string{"GPU-A", "GPU-B"})
	if err != nil {
		t.Fatal(err)
	}
	if len(gpus) != 2 || gpus[0].Err == "" || gpus[1].Err != "" || gpus[1].UsedMiB != 1000 {
		t.Fatalf("per-GPU results = %#v, want GPU-A failed and GPU-B healthy", gpus)
	}
}

func TestNvidiaPlacement_SampledAtBeforeProcessQuery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake nvidia-smi uses a POSIX shell")
	}
	binDir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *--query-gpu=*) printf 'GPU-C, 24576, 1000, 512\n' ;;
  *--query-compute-apps=*) exec sleep 0.45 ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "nvidia-smi"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, query := range []struct {
		name string
		run  func(context.Context) ([]NvidiaPlacementGPU, error)
	}{
		{name: "all devices", run: QueryNvidiaPlacement},
		{name: "configured device", run: func(ctx context.Context) ([]NvidiaPlacementGPU, error) {
			return QueryNvidiaPlacementFor(ctx, []string{"GPU-C"})
		}},
	} {
		t.Run(query.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			gpus, err := query.run(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(gpus) != 1 || gpus[0].Err != "" {
				t.Fatalf("placement query result = %#v", gpus)
			}
			if age := time.Since(gpus[0].SampledAt); age < 350*time.Millisecond {
				t.Fatalf("sample timestamp age %s, want it to include the slow process query", age)
			}
		})
	}
}
