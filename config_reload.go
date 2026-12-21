package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type reloadHashTracker struct {
	mu          sync.Mutex
	lastApplied [32]byte
}

func (t *reloadHashTracker) needsReload(current [32]byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return current != t.lastApplied
}

func (t *reloadHashTracker) markApplied(current [32]byte) {
	t.mu.Lock()
	t.lastApplied = current
	t.mu.Unlock()
}

func hashConfigSources(configPath, configDir string) ([32]byte, error) {
	var sources []string
	if configPath != "" {
		sources = append(sources, configPath)
	}
	if configDir != "" {
		entries, err := os.ReadDir(configDir)
		if err != nil {
			return [32]byte{}, fmt.Errorf("read config directory %s: %w", configDir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || (!strings.HasSuffix(entry.Name(), ".yml") && !strings.HasSuffix(entry.Name(), ".yaml")) {
				continue
			}
			sources = append(sources, filepath.Join(configDir, entry.Name()))
		}
	}
	if len(sources) == 0 {
		return [32]byte{}, fmt.Errorf("no configuration sources found")
	}

	hash := sha256.New()
	for _, path := range sources {
		data, err := os.ReadFile(path)
		if err != nil {
			return [32]byte{}, fmt.Errorf("read config source %s: %w", path, err)
		}
		_, _ = hash.Write([]byte(filepath.Clean(path)))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write(data)
		_, _ = hash.Write([]byte{0})
	}
	var sum [32]byte
	copy(sum[:], hash.Sum(nil))
	return sum, nil
}
