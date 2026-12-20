//go:build !windows

package modelmanager

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func diskIdentity(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("filesystem device is unavailable for %s", resolved)
	}
	return fmt.Sprintf("dev:%d", uint64(stat.Dev)), nil
}
