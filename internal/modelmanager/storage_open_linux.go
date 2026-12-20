//go:build linux

package modelmanager

import (
	"os"
	"path/filepath"
	"strconv"
)

// openFileIdentities protects files held open by any visible process. A
// process may still close its descriptor immediately after this read; P5
// performs the authoritative check again immediately before removal.
func openFileIdentities() map[fileIdentity]bool {
	opened := map[fileIdentity]bool{}
	processes, err := os.ReadDir("/proc")
	if err != nil {
		return opened
	}
	for _, process := range processes {
		if _, err := strconv.Atoi(process.Name()); err != nil {
			continue
		}
		fds, err := os.ReadDir(filepath.Join("/proc", process.Name(), "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			info, err := os.Stat(filepath.Join("/proc", process.Name(), "fd", fd.Name()))
			if err == nil {
				opened[identityOf(fd.Name(), info)] = true
			}
		}
	}
	return opened
}
