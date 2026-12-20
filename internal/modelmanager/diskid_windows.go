//go:build windows

package modelmanager

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func diskIdentity(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(resolved); err != nil {
		return "", err
	}
	volume := filepath.VolumeName(resolved)
	if volume == "" {
		return "", fmt.Errorf("filesystem volume is unavailable for %s", resolved)
	}
	return "volume:" + strings.ToUpper(volume), nil
}
