package router

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func gpuProbeStatuses(present map[string]bool) map[string]gpuProbeStatus {
	statuses := make(map[string]gpuProbeStatus, len(present))
	for uuid, online := range present {
		if online {
			statuses[uuid] = gpuProbeOnline
		} else {
			statuses[uuid] = gpuProbeExplicitError
		}
	}
	return statuses
}

func TestGPUInventory_OfflineIsolatedRecoveryRequiresThreePolls(t *testing.T) {
	online := map[string]bool{"GPU-A": true, "GPU-B": true}
	m := newGPUInventoryMonitor([]string{"GPU-A", "GPU-B"}, func(context.Context) (map[string]gpuProbeStatus, bool, error) {
		copy := map[string]bool{}
		for id, present := range online {
			copy[id] = present
		}
		return gpuProbeStatuses(copy), true, nil
	})
	ctx := context.Background()
	if _, err := m.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	online = map[string]bool{"GPU-A": true}
	if changed, err := m.Poll(ctx); err != nil || !changed {
		t.Fatalf("offline poll changed=%t err=%v", changed, err)
	}
	aKnown, aOnline := m.Online("GPU-A")
	bKnown, bOnline := m.Online("GPU-B")
	if !aKnown || !aOnline || !bKnown || bOnline || !m.Suspect("GPU-B") {
		t.Fatalf("states after isolated failure: A=(%t,%t) B=(%t,%t)", aKnown, aOnline, bKnown, bOnline)
	}
	if changed, err := m.Poll(ctx); err != nil || !changed {
		t.Fatalf("second failure poll changed=%t err=%v", changed, err)
	}
	online["GPU-B"] = true
	for poll := 1; poll <= 2; poll++ {
		if _, err := m.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if known, isOnline := m.Online("GPU-B"); !known || isOnline {
			t.Fatalf("GPU-B recovered after only %d probes", poll)
		}
	}
	if changed, err := m.Poll(ctx); err != nil || !changed {
		t.Fatalf("third recovery poll changed=%t err=%v", changed, err)
	}
	if known, isOnline := m.Online("GPU-B"); !known || !isOnline {
		t.Fatalf("GPU-B state after three probes: %t %t", known, isOnline)
	}
}

func TestGPUInventory_UnavailableProbePreservesUnknownBehavior(t *testing.T) {
	available := false
	m := newGPUInventoryMonitor([]string{"GPU-A"}, func(context.Context) (map[string]gpuProbeStatus, bool, error) {
		if !available {
			return nil, false, nil
		}
		return map[string]gpuProbeStatus{"GPU-A": gpuProbeOnline}, true, nil
	})
	if changed, err := m.Poll(context.Background()); err != nil || changed {
		t.Fatalf("unavailable inventory changed=%t err=%v", changed, err)
	}
	if known, online := m.Online("GPU-A"); known || !online {
		t.Fatalf("unknown GPU state = known:%t online:%t", known, online)
	}
	available = true
	if _, err := m.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	available = false
	changed, err := m.Poll(context.Background())
	if err != nil || !changed {
		t.Fatalf("inventory disappearance changed=%t err=%v", changed, err)
	}
	if known, online := m.Online("GPU-A"); !known || online {
		t.Fatalf("known inventory failure must fail closed: known:%t online:%t", known, online)
	}
}

func TestGPUInventory_TimeoutRequiresFourConsecutiveProbes(t *testing.T) {
	m := newGPUInventoryMonitor([]string{"GPU-A"}, func(context.Context) (map[string]gpuProbeStatus, bool, error) {
		return map[string]gpuProbeStatus{"GPU-A": gpuProbeTimeout}, true, nil
	})
	for i := 1; i <= 3; i++ {
		if _, err := m.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !m.Suspect("GPU-A") {
			t.Fatalf("probe %d should remain SUSPECT", i)
		}
		if known, online := m.Online("GPU-A"); !known || online {
			t.Fatalf("probe %d state known=%t usable=%t", i, known, online)
		}
	}
	if _, err := m.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.Suspect("GPU-A") {
		t.Fatal("four consecutive timeouts did not mark GPU OFFLINE")
	}
	if known, online := m.Online("GPU-A"); !known || online {
		t.Fatalf("offline state known=%t usable=%t", known, online)
	}
}

func TestGPUStartCircuit_OpensAfterThreeFailuresAndResetsOnSuccess(t *testing.T) {
	b := &baseRouter{logger: nil}
	for i := 1; i <= 3; i++ {
		b.recordGPUStartFailure("m", []string{"GPU-A"})
		if got := b.gpuStartBlocked("m", "GPU-A"); got != (i == 3) {
			t.Fatalf("failure %d blocked=%t", i, got)
		}
	}
	b.resetGPUStartFailures("m", []string{"GPU-A"})
	if b.gpuStartBlocked("m", "GPU-A") {
		t.Fatal("successful start did not reset the model/GPU circuit")
	}
}

func TestGPUInventory_Xid79DuringLoadAndIdleThenRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake nvidia-smi uses a POSIX shell")
	}
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state")
	if err := os.WriteFile(statePath, []byte("xid"), 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$1" != -i ]; then
  echo 'Unable to determine the device handle for GPU1: 0000:04:00.0: Unknown Error' >&2
  exit 1
fi
case "$2" in
  GPU-A) echo GPU-A; exit 0 ;;
  GPU-B) if [ "$(cat "$NVIDIA_FAKE_STATE")" = recovered ]; then echo GPU-B; exit 0; fi; exit 1 ;;
esac
exit 2
`
	bin := filepath.Join(dir, "nvidia-smi")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NVIDIA_FAKE_STATE", statePath)
	monitor := newGPUInventoryMonitor([]string{"GPU-A", "GPU-B"}, func(ctx context.Context) (map[string]gpuProbeStatus, bool, error) {
		return probeConfiguredNvidiaDetailed(ctx, []string{"GPU-A", "GPU-B"})
	})
	for i, phase := range []string{"while model is loading", "while idle"} {
		if _, err := monitor.Poll(context.Background()); err != nil {
			t.Fatalf("%s poll: %v", phase, err)
		}
		if known, online := monitor.Online("GPU-A"); !known || !online {
			t.Fatalf("surviving GPU marked unavailable %s", phase)
		}
		if known, online := monitor.Online("GPU-B"); !known || online || (i == 0 && !monitor.Suspect("GPU-B")) {
			t.Fatalf("failed GPU remains online %s", phase)
		}
	}
	if err := os.WriteFile(statePath, []byte("recovered"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 3; i++ {
		if _, err := monitor.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
		if known, online := monitor.Online("GPU-B"); !known || online {
			t.Fatalf("GPU-B recovered after %d probes", i)
		}
	}
	changed, err := monitor.Poll(context.Background())
	if err != nil || !changed {
		t.Fatalf("third recovery probe changed=%t err=%v", changed, err)
	}
	if known, online := monitor.Online("GPU-B"); !known || !online {
		t.Fatalf("GPU-B not restored: known=%t online=%t", known, online)
	}
}

func TestGPUInventory_GlobalAndEveryPerGPUQueryFailClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake nvidia-smi uses a POSIX shell")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "nvidia-smi")
	script := "#!/bin/sh\necho 'Unable to determine the device handle for GPU1: 0000:04:00.0: Unknown Error' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	monitor := newGPUInventoryMonitor([]string{"GPU-A", "GPU-B"}, func(ctx context.Context) (map[string]gpuProbeStatus, bool, error) {
		return probeConfiguredNvidiaDetailed(ctx, []string{"GPU-A", "GPU-B"})
	})
	changed, err := monitor.Poll(context.Background())
	if err != nil || !changed {
		t.Fatalf("failed inventory changed=%t err=%v", changed, err)
	}
	if _, err := monitor.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, uuid := range []string{"GPU-A", "GPU-B"} {
		if known, online := monitor.Online(uuid); !known || online {
			t.Fatalf("GPU %s state known=%t online=%t; all failed probes must fail closed", uuid, known, online)
		}
	}
}
