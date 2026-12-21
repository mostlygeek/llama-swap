//go:build linux

package process

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestProcess_LinuxParentDeathStopsChild(t *testing.T) {
	if os.Getenv("LLAMA_SWAP_PDEATHSIG_PARENT") == "1" {
		runParentDeathHelper(t)
		return
	}

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	readyFile := filepath.Join(dir, "child.ready")
	exitFile := filepath.Join(dir, "child.exited")
	t.Setenv("LLAMA_SWAP_PDEATHSIG_PID", pidFile)
	t.Setenv("LLAMA_SWAP_PDEATHSIG_READY", readyFile)
	t.Setenv("LLAMA_SWAP_PDEATHSIG_EXIT", exitFile)

	parent := exec.Command(os.Args[0], "-test.run=^TestProcess_LinuxParentDeathStopsChild$")
	parent.Env = append(os.Environ(), "LLAMA_SWAP_PDEATHSIG_PARENT=1")
	if err := parent.Run(); err == nil {
		t.Fatal("parent helper exited normally; wanted SIGKILL")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(exitFile); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if data, err := os.ReadFile(pidFile); err == nil {
		if pid, parseErr := strconv.Atoi(string(data)); parseErr == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	t.Fatal("upstream child did not exit after its parent was killed")
}

func TestProcess_LinuxParentDeathChild(t *testing.T) {
	if os.Getenv("LLAMA_SWAP_PDEATHSIG_CHILD") != "1" {
		return
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	if err := os.WriteFile(os.Getenv("LLAMA_SWAP_PDEATHSIG_READY"), []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-signals
	if err := os.WriteFile(os.Getenv("LLAMA_SWAP_PDEATHSIG_EXIT"), []byte("exited"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func runParentDeathHelper(t *testing.T) {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^TestProcess_LinuxParentDeathChild$")
	child.Env = append(os.Environ(), "LLAMA_SWAP_PDEATHSIG_CHILD=1")
	setProcAttributes(child)
	if _, err := startProcess(child); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("LLAMA_SWAP_PDEATHSIG_PID"), []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(os.Getenv("LLAMA_SWAP_PDEATHSIG_READY")); err == nil {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("child did not become ready")
}
