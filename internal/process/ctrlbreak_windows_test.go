//go:build windows

package process

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"golang.org/x/sys/windows"
)

const (
	ctrlBreakTargetDir  = "CTRL_BREAK_TARGET_DIR"
	ctrlBreakTargetMode = "CTRL_BREAK_TARGET_MODE"
	ctrlBreakTargetRun  = "-test.run=^TestCtrlBreak_Target$"
	ctrlBreakSenderRun  = "-test.run=^TestCtrlBreak_Sender$"
)

// TestCtrlBreak_Target is the upstream the other tests in this file start. It
// records "ready", then "flushed" once it has shut down gracefully.
func TestCtrlBreak_Target(t *testing.T) {
	dir := os.Getenv(ctrlBreakTargetDir)
	if dir == "" {
		t.Skip("only runs as a child process")
	}
	mark := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	mark("ready")

	select {
	case <-sig:
	case <-time.After(30 * time.Second):
		t.Fatal("no Ctrl+Break received")
	}
	mark("signalled")
	if os.Getenv(ctrlBreakTargetMode) == "ignore" {
		time.Sleep(30 * time.Second)
	}
	// Stands in for llama-server writing its prompt cache to disk.
	time.Sleep(500 * time.Millisecond)
	mark("flushed")
}

// TestCtrlBreak_Sender is the cmdStop of the other tests in this file, and
// stands in for `llama-swap -send-ctrl-break ${PID}`.
func TestCtrlBreak_Sender(t *testing.T) {
	if flag.NArg() != 1 {
		t.Skip("only runs as a child process")
	}
	pid, err := strconv.ParseUint(flag.Arg(0), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := SendCtrlBreak(uint(pid)); err != nil {
		t.Fatal(err)
	}
}

func testExecutable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fileExists(path) {
			return
		}
		time.Sleep(testPollInterval)
	}
	t.Fatalf("%s was not created", filepath.Base(path))
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func startCtrlBreakTarget(t *testing.T, cmd, dir, mode string) *ProcessCommand {
	t.Helper()
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           cmd,
		CmdStop:       fmt.Sprintf(`"%s" %s ${PID}`, filepath.ToSlash(testExecutable(t)), ctrlBreakSenderRun),
		Env:           []string{ctrlBreakTargetDir + "=" + dir, ctrlBreakTargetMode + "=" + mode},
		Proxy:         fmt.Sprintf("http://127.0.0.1:%d", getFreePort(t)),
		CheckEndpoint: "none",
	})
	runAsync(t, p)
	waitForFile(t, filepath.Join(dir, "ready"))
	return p
}

func TestProcessCommand_CtrlBreakCmdStopLetsUpstreamShutDown(t *testing.T) {
	exe := testExecutable(t)
	batch := filepath.Join(t.TempDir(), "run.bat")
	script := fmt.Sprintf("@echo off\r\n\"%s\" \"%s\"\r\n", exe, ctrlBreakTargetRun)
	if err := os.WriteFile(batch, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, cmd := range map[string]string{
		"direct":        fmt.Sprintf(`"%s" %s`, filepath.ToSlash(exe), ctrlBreakTargetRun),
		"batch wrapper": fmt.Sprintf(`cmd.exe /c "%s"`, filepath.ToSlash(batch)),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p := startCtrlBreakTarget(t, cmd, dir, "")

			start := time.Now()
			if err := p.Stop(15 * time.Second); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if !fileExists(filepath.Join(dir, "flushed")) {
				t.Error("upstream was killed before it finished shutting down")
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Errorf("Stop took %v, want the upstream's own shutdown time", elapsed)
			}
		})
	}
}

func TestProcessCommand_CtrlBreakCmdStopIgnoredIsForceKilled(t *testing.T) {
	dir := t.TempDir()
	target := fmt.Sprintf(`"%s" %s`, filepath.ToSlash(testExecutable(t)), ctrlBreakTargetRun)
	p := startCtrlBreakTarget(t, target, dir, "ignore")

	start := time.Now()
	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !fileExists(filepath.Join(dir, "signalled")) {
		t.Error("upstream never received Ctrl+Break")
	}
	if fileExists(filepath.Join(dir, "flushed")) {
		t.Error("upstream was not force-killed")
	}
	if elapsed := time.Since(start); elapsed < testStopTimeout {
		t.Errorf("Stop returned after %v, before the %v timeout", elapsed, testStopTimeout)
	}
}

// A process without a console cannot receive Ctrl+Break, so the command has to
// fail instead of signalling another console.
func TestCtrlBreak_NoConsole(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(testExecutable(t), ctrlBreakTargetRun)
	cmd.Env = append(os.Environ(), ctrlBreakTargetDir+"="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	waitForFile(t, filepath.Join(dir, "ready"))

	sender := exec.Command(testExecutable(t), ctrlBreakSenderRun, strconv.Itoa(cmd.Process.Pid))
	setProcAttributes(sender)
	if out, err := sender.CombinedOutput(); err == nil {
		t.Errorf("sending to a process without a console succeeded: %s", out)
	}
	if fileExists(filepath.Join(dir, "signalled")) {
		t.Error("process without a console was signalled")
	}
}

// Truncated to 32 bits, this is the ID of a process that can be signalled.
func TestCtrlBreak_PIDOutOfRange(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(testExecutable(t), ctrlBreakTargetRun)
	cmd.Env = append(os.Environ(), ctrlBreakTargetDir+"="+dir)
	setProcAttributes(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	waitForFile(t, filepath.Join(dir, "ready"))

	sender := exec.Command(testExecutable(t), ctrlBreakSenderRun, strconv.FormatUint(1<<32+uint64(cmd.Process.Pid), 10))
	setProcAttributes(sender)
	if out, err := sender.CombinedOutput(); err == nil {
		t.Errorf("sending to an out-of-range process ID succeeded: %s", out)
	}
	if fileExists(filepath.Join(dir, "signalled")) {
		t.Error("another process was signalled")
	}
}
