package modelmanager

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

func TestModelManager_StorageInventoryIsReadOnlyAndListsAllLeftoverKinds(t *testing.T) {
	disk, cfgDir := t.TempDir(), t.TempDir()
	used := filepath.Join(disk, "used.gguf")
	unused := filepath.Join(disk, "unused.gguf")
	listedUnused := filepath.Join(disk, "listed-unused.gguf")
	partialDest := filepath.Join(disk, "download.gguf")
	partial := partialPath(partialDest, "https://example.test/download.gguf")
	pausedDest := filepath.Join(disk, "paused.gguf")
	pausedPartial := partialPath(pausedDest, "https://example.test/paused.gguf")
	failedDest := filepath.Join(disk, "failed-retry.gguf")
	incomplete := filepath.Join(disk, "incomplete-00001-of-00002.gguf")
	temp := filepath.Join(disk, ".manager-candidate-stale.tmp")
	empty := filepath.Join(disk, "owner", "repo")
	duplicateA, duplicateB := filepath.Join(disk, "copy-a.safetensors"), filepath.Join(disk, "copy-b.safetensors")
	for _, file := range []string{used, unused, listedUnused, partial, pausedDest, pausedPartial, failedDest, incomplete, temp, duplicateA, duplicateB} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		data := []byte(filepath.Base(file))
		if file == duplicateB {
			data = []byte(filepath.Base(duplicateA))
		}
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(empty, 0700); err != nil {
		t.Fatal(err)
	}
	openUnused, err := os.Open(unused)
	if err != nil {
		t.Fatal(err)
	}
	defer openUnused.Close()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	for i := 0; i < 12; i++ {
		backup := cfgPath + ".bak-manager-old-" + strconv.Itoa(i)
		if err := os.WriteFile(backup, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-10 * 24 * time.Hour)
		if err := os.Chtimes(backup, old, old); err != nil {
			t.Fatal(err)
		}
	}
	recent := cfgPath + ".bak-manager-recent"
	if err := os.WriteFile(recent, []byte("recent"), 0600); err != nil {
		t.Fatal(err)
	}
	recentTime := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(recent, recentTime, recentTime); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf("models:\n  active:\n    cmd: %q\nmodelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs:\n    - {id: models, path: %q}\n", "/bin/true --port ${PORT} --model "+used, disk)
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	m := New(cfgPath, "", nil)
	defer m.queue.closePersistence()
	m.queue.mu.Lock()
	m.queue.tasks["paused"] = &Task{ID: "paused", Kind: "download", State: TaskPaused, Resume: &DownloadResume{Files: []DownloadPart{{Dest: pausedDest, URL: "https://example.test/paused.gguf"}}}}
	m.queue.tasks["failed"] = &Task{ID: "failed", Kind: "download", State: TaskFailed, Resume: &DownloadResume{Files: []DownloadPart{{Dest: failedDest, URL: "https://example.test/failed.gguf"}}}}
	m.queue.order = []string{"paused", "failed"}
	m.queue.mu.Unlock()
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m.Attach(cfg, &fakeRuntime{})

	if w := call(m, http.MethodGet, "/api/manager/storage", "", nil, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated storage = %d", w.Code)
	}
	w := call(m, http.MethodGet, "/api/manager/storage/leftovers", "secret", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("leftovers: %d %s", w.Code, w.Body)
	}
	var response struct {
		Items []StorageItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, item := range response.Items {
		kinds[item.Kind] = true
		if item.Kind != "manager_temp" || item.Size != 0 {
			if item.Identity == "" || item.ModifiedAt.IsZero() {
				t.Errorf("incomplete inventory identity or timestamp: %+v", item)
			}
		}
	}
	for _, kind := range []string{"partial_download", "incomplete_model", "config_backup", "manager_temp", "unused_model", "duplicate"} {
		if !kinds[kind] {
			t.Errorf("inventory lacks kind %q: %+v", kind, kinds)
		}
	}
	if kinds["config_backup"] {
		count := 0
		for _, item := range response.Items {
			if item.Kind == "config_backup" {
				count++
			}
		}
		if count != 3 {
			t.Errorf("old backup candidates=%d, want the three beyond the retained ten", count)
		}
	}
	if slices.ContainsFunc(response.Items, func(item StorageItem) bool {
		return item.Path == recent || item.Path == used || item.Path == pausedDest || item.Path == pausedPartial || item.Path == failedDest || runtime.GOOS == "linux" && item.Path == unused
	}) {
		t.Fatal("recent, configured, paused-download, or process-open file was listed as a leftover")
	}
	duplicate, ok := findStorageItem(response.Items, "duplicate", duplicateB)
	if !ok || duplicate.DuplicateOf != duplicateA || duplicate.Reason == "" {
		t.Fatalf("duplicate explanation = %+v, found=%v", duplicate, ok)
	}

	w = call(m, http.MethodGet, "/api/manager/storage", "secret", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("storage: %d %s", w.Code, w.Body)
	}
	var summary struct {
		Devices []StorageDevice `json:"devices"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if len(summary.Devices) != 1 {
		t.Fatalf("storage devices = %d, want one actual filesystem for both paths", len(summary.Devices))
	}
	var foundModels bool
	for _, device := range summary.Devices {
		if slices.Contains(device.Paths, disk) {
			foundModels = true
			if device.InUseBytes == 0 || device.UnconfiguredBytes == 0 || device.LeftoverBytes == 0 || device.FreeBytes == 0 || !slices.Contains(device.Paths, cfgDir) {
				t.Errorf("incomplete disk categories: %+v", device)
			}
		}
	}
	if !foundModels {
		t.Fatalf("configured model disk absent: %+v", summary.Devices)
	}
	if w := call(m, http.MethodPost, "/api/manager/storage/delete", "secret", struct{}{}, nil); w.Code == http.StatusOK || w.Code == http.StatusAccepted {
		t.Fatalf("storage unexpectedly exposes deletion: %d %s", w.Code, w.Body)
	}
}

func findStorageItem(items []StorageItem, kind, path string) (StorageItem, bool) {
	for _, item := range items {
		if item.Kind == kind && item.Path == path {
			return item, true
		}
	}
	return StorageItem{}, false
}
