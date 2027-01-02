package configwatcher

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DirWatcher polls a directory for changes to its set of *.yml / *.yaml files.
// It fires OnChange when a file is added, removed, replaced, or has its mod time/size
// change. Like Watcher it is poll-based so it works in Docker bind-mounts and
// k8s ConfigMap projections where inotify is unreliable.
//
// The baseline poll establishes initial state and does not fire OnChange.
type DirWatcher struct {
	Path     string
	Interval time.Duration
	OnChange func()
}

// dirSnapshot is an ordered map of file name -> file state. The ordering is
// derived from sorted filenames so two snapshots compare deterministically
// regardless of readdir order. exists reflects whether the directory was
// readable at scan time; a missing directory yields exists=false.
type dirSnapshot struct {
	exists bool
	names  []string
	states map[string]os.FileInfo
}

func newDirSnapshot() dirSnapshot {
	return dirSnapshot{states: make(map[string]os.FileInfo)}
}

// equal reports whether two snapshots describe the same file set and per-file
// state. A missing directory (exists=false) is treated as equal to any other
// missing directory regardless of cached names.
func (s dirSnapshot) equal(other dirSnapshot) bool {
	if !s.exists && !other.exists {
		return true
	}
	if s.exists != other.exists {
		return false
	}
	if len(s.names) != len(other.names) {
		return false
	}
	for i, n := range s.names {
		if other.names[i] != n {
			return false
		}
	}
	for _, n := range s.names {
		a, b := s.states[n], other.states[n]
		if changed(a, b) {
			return false
		}
	}
	return true
}

// hasNewEmptyFile ignores unchanged empty fragments, which are valid
// alongside the other YAML files in a directory.
func (s dirSnapshot) hasNewEmptyFile(prev dirSnapshot) bool {
	for name, state := range s.states {
		if state != nil && state.Size() == 0 && changed(prev.states[name], state) {
			return true
		}
	}
	return false
}

// Run blocks until ctx is canceled. It polls Path on Interval and invokes
// OnChange whenever the directory's YAML file set changes.
//
// Policy mirrors the single-file Watcher: disappearance (directory missing or
// empty) is treated as a transient rename-style write and stays quiet; the
// transition back to present-with-content fires OnChange.
func (w *DirWatcher) Run(ctx context.Context) {
	Prepare("", w.Path, w.Interval)(ctx, w.OnChange)
}

// scanDir returns a snapshot of the *.yml/*.yaml files in dir. If the
// directory cannot be read (missing, permission denied) the snapshot reports
// exists=false; the next successful scan will detect the recovery and fire
// OnChange.
func scanDir(dir string) dirSnapshot {
	snap := newDirSnapshot()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return snap // exists=false
	}
	snap.exists = true
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			continue
		}
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			// File disappeared between ReadDir and Stat; skip it — the
			// next poll will observe the removal cleanly.
			continue
		}
		snap.names = append(snap.names, name)
		snap.states[name] = fi
	}
	sort.Strings(snap.names)
	return snap
}
