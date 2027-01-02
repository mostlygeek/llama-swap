// Package configwatcher provides a simple cross-platform file watcher based
// on os.Stat polling. It works correctly inside Docker containers where the
// config file is bind-mounted as an individual file, and for k8s ConfigMap
// projections (which present the file as a symlink to an atomically swapped
// target) — both cases where inotify-based watchers are unreliable.
package configwatcher

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"time"
)

const DefaultInterval = 2 * time.Second

type Watcher struct {
	Path     string
	Interval time.Duration
	OnChange func()
}

// Run blocks until ctx is canceled. It polls Path on Interval and invokes
// OnChange when the file is replaced, its modification time or size changes, or when
// the file reappears after being missing. The baseline poll establishes
// initial state and does not fire OnChange.
func (w *Watcher) Run(ctx context.Context) {
	Prepare(w.Path, "", w.Interval)(ctx, w.OnChange)
}

// Prepared starts polling a previously sampled set of config sources.
type Prepared func(ctx context.Context, onChange func())

type sources struct {
	file os.FileInfo
	dir  dirSnapshot
}

// Prepare samples both sources before the initial load. A single ticker
// checks them together because every reload reads the whole configuration.
func Prepare(path, dir string, interval time.Duration) Prepared {
	if interval <= 0 {
		interval = DefaultInterval
	}
	scan := func() sources {
		var s sources
		if path != "" {
			s.file = stat(path)
		}
		if dir != "" {
			s.dir = scanDir(dir)
		}
		return s
	}
	initial := scan()
	return func(ctx context.Context, onChange func()) {
		prev := initial
		var pendingFile, pendingDir bool
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cur := scan()
				fileChanged := changed(prev.file, cur.file)
				dirChanged := len(cur.dir.names) > 0 && !prev.dir.equal(cur.dir)
				// A disappearing source stays quiet. If a file was just
				// truncated, wait one poll for the write to finish. A stable
				// empty file is a valid edit, even with no further changes.
				// Keep each edited source pending until both are ready. If a
				// truncated fragment disappears, the base edit still matters.
				pendingFile = fileChanged || (pendingFile && cur.file != nil)
				pendingDir = dirChanged || (pendingDir && len(cur.dir.names) > 0)
				prevDir := prev.dir
				prev = cur
				if (fileChanged && cur.file.Size() == 0) || (dirChanged && cur.dir.hasNewEmptyFile(prevDir)) {
					continue
				}
				if (pendingFile || pendingDir) && onChange != nil {
					pendingFile, pendingDir = false, false
					onChange()
				}
			}
		}
	}
}

func stat(path string) os.FileInfo {
	fi, err := os.Stat(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("configwatcher: stat %s: %v", path, err)
		}
		return nil
	}
	// On Windows, os.Stat defers reading the file ID until SameFile.
	// Cache it now, while the path still points to the sampled file.
	os.SameFile(fi, fi)
	return fi
}

func changed(prev, cur os.FileInfo) bool {
	// Present → missing: stay quiet (likely a transient rename-style write).
	// Missing → present: fire so we reload as soon as the file comes back.
	if cur == nil {
		return false
	}
	if prev == nil {
		return true
	}
	// Atomic replacements can preserve both size and modification time.
	return prev.Size() != cur.Size() || !prev.ModTime().Equal(cur.ModTime()) || !os.SameFile(prev, cur)
}
