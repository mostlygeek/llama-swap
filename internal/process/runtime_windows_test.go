//go:build windows

package process

import (
	"os"
	"os/exec"
	"testing"
)

// taskkillProcessTree discards taskkill's localized output; a failed kill
// still returns an error.
func TestProcess_taskkillDiscardsOutputOnFailure(t *testing.T) {
	cmd := &exec.Cmd{Process: &os.Process{Pid: 999999}}
	if err := taskkillProcessTree(cmd, true); err == nil {
		t.Fatal("expected an error for a nonexistent PID")
	}
}

func TestProcess_taskkillNilCmdIsNoop(t *testing.T) {
	if err := taskkillProcessTree(nil, true); err != nil {
		t.Fatalf("nil cmd should be a no-op, got: %v", err)
	}
	if err := taskkillProcessTree(&exec.Cmd{}, true); err != nil {
		t.Fatalf("cmd without a process should be a no-op, got: %v", err)
	}
}
