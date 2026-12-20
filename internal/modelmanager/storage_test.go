package modelmanager

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

func TestModelManager_StorageInventoryIsReadOnlyAndListsAllLeftoverKinds(t *testing.T) {
	disk, cfgDir := t.TempDir(), t.TempDir()
	used := filepath.Join(disk, "used.gguf")
	unused := filepath.Join(disk, "unused.gguf")
	listedUnused := filepath.Join(disk, "listed-unused.gguf")
	vision := filepath.Join(disk, "mmproj-unused.gguf")
	draft := filepath.Join(disk, "draft-unused.gguf")
	partialDest := filepath.Join(disk, "download.gguf")
	partial := partialPath(partialDest, "https://example.test/download.gguf")
	pausedDest := filepath.Join(disk, "paused.gguf")
	pausedPartial := partialPath(pausedDest, "https://example.test/paused.gguf")
	failedDest := filepath.Join(disk, "failed-retry.gguf")
	incomplete := filepath.Join(disk, "incomplete-00001-of-00002.gguf")
	temp := filepath.Join(disk, ".manager-candidate-stale.tmp")
	recentTemp := filepath.Join(disk, ".manager-write-recent.tmp")
	foreignTemp := filepath.Join(disk, "service.manager-candidate-foreign.tmp")
	empty := filepath.Join(disk, "owner", "repo")
	usedFolder := filepath.Join(disk, "owner", "used")
	activeFolder := filepath.Join(disk, "owner", "active")
	configuredFolder := filepath.Join(disk, "owner", "configured")
	duplicateA, duplicateB := filepath.Join(disk, "copy-a.gguf"), filepath.Join(disk, "copy-b.gguf")
	for _, file := range []string{used, unused, listedUnused, vision, draft, partial, pausedDest, pausedPartial, failedDest, incomplete, temp, recentTemp, foreignTemp, duplicateA, duplicateB} {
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
	oldTemp := time.Now().Add(-2 * time.Hour)
	for _, old := range []string{temp, foreignTemp} {
		if err := os.Chtimes(old, oldTemp, oldTemp); err != nil {
			t.Fatal(err)
		}
	}
	for _, folder := range []string{empty, usedFolder, activeFolder, configuredFolder} {
		if err := os.MkdirAll(folder, 0700); err != nil {
			t.Fatal(err)
		}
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
	raw := fmt.Sprintf("models:\n  active:\n    cmd: %q\nmodelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs:\n    - {id: models, path: %q}\n    - {id: nested, path: %q, kind: assets}\n", "/bin/true --port ${PORT} --model "+used+" --models "+usedFolder, disk, configuredFolder)
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	m := New(cfgPath, "", nil)
	defer m.queue.closePersistence()
	m.queue.mu.Lock()
	m.queue.tasks["paused"] = &Task{ID: "paused", Kind: "download", State: TaskPaused, Resume: &DownloadResume{Files: []DownloadPart{{Dest: pausedDest, URL: "https://example.test/paused.gguf"}}}}
	m.queue.tasks["failed"] = &Task{ID: "failed", Kind: "download", State: TaskFailed, Resume: &DownloadResume{Files: []DownloadPart{{Dest: failedDest, URL: "https://example.test/failed.gguf"}}}}
	m.queue.tasks["writing"] = &Task{ID: "writing", Kind: "download", State: TaskInterrupted, Resume: &DownloadResume{Files: []DownloadPart{{Dest: filepath.Join(activeFolder, "soon.gguf"), URL: "https://example.test/soon.gguf"}}}}
	m.queue.order = []string{"paused", "failed", "writing"}
	m.queue.mu.Unlock()
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m.Attach(cfg, &fakeRuntime{})
	if m.storageDirectoryProtected(empty, cfg) {
		t.Fatalf("test candidate directory unexpectedly protected: %s", empty)
	}

	if w := call(m, http.MethodGet, "/api/manager/storage", "", nil, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated storage = %d", w.Code)
	}
	w := call(m, http.MethodGet, "/api/manager/storage", "secret", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("storage before duplicate scan: %d %s", w.Code, w.Body)
	}
	m.storageHashMu.Lock()
	if len(m.storageHashes) != 0 {
		m.storageHashMu.Unlock()
		t.Fatal("GET /storage read model content for duplicate checks")
	}
	m.storageHashMu.Unlock()
	w = call(m, http.MethodPost, "/api/manager/storage/duplicates", "secret", struct{}{}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("duplicate scan: %d %s", w.Code, w.Body)
	}
	var scan Task
	if err := json.Unmarshal(w.Body.Bytes(), &scan); err != nil {
		t.Fatal(err)
	}
	if scan.Kind != "storage-scan" {
		t.Fatalf("duplicate scan task kind = %q", scan.Kind)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := m.queue.get(scan.ID)
		if ok && (current.State == TaskDone || current.State == TaskFailed || current.State == TaskCancelled) {
			scan = current
			break
		}
		time.Sleep(time.Millisecond)
	}
	if scan.State != TaskDone {
		t.Fatalf("duplicate scan task = %+v", scan)
	}
	w = call(m, http.MethodGet, "/api/manager/storage/leftovers", "secret", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("leftovers: %d %s", w.Code, w.Body)
	}
	if bytes.Contains(w.Body.Bytes(), []byte(`"reason"`)) {
		t.Fatal("storage API returned display text instead of kind data")
	}
	var response struct {
		Items []StorageItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	foundEmpty := false
	for _, item := range response.Items {
		kinds[item.Kind] = true
		foundEmpty = foundEmpty || item.Kind == "manager_temp" && item.Path == empty
		if item.Kind != "manager_temp" || item.Size != 0 {
			if item.Identity == "" || item.ModifiedAt.IsZero() {
				t.Errorf("incomplete inventory identity or timestamp: %+v", item)
			}
		}
		if item.Kind == "manager_temp" && (item.Path == usedFolder || item.Path == activeFolder || item.Path == configuredFolder) {
			t.Errorf("protected empty folder listed: %s", item.Path)
		}
	}
	if !foundEmpty {
		t.Fatalf("recognized empty download folder was not listed: %+v", response.Items)
	}
	for _, kind := range []string{"partial_download", "incomplete_model", "config_backup", "manager_temp", "unused_model"} {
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
		return item.Path == recent || item.Path == used || item.Path == pausedDest || item.Path == pausedPartial || item.Path == failedDest || item.Path == recentTemp || item.Path == foreignTemp || runtime.GOOS == "linux" && item.Path == unused
	}) {
		t.Fatal("recent, unrelated, configured, paused-download, or process-open file was listed as a leftover")
	}
	duplicate, ok := findStorageItem(response.Items, "unused_model", duplicateB)
	if !ok || duplicate.DuplicateOf != duplicateA {
		t.Fatalf("duplicate explanation = %+v, found=%v", duplicate, ok)
	}
	duplicateRows := 0
	var visionItem, draftItem StorageItem
	for _, item := range response.Items {
		if item.Path == duplicateB {
			duplicateRows++
		}
		if item.Path == vision {
			visionItem = item
		}
		if item.Path == draft {
			draftItem = item
		}
	}
	if duplicateRows != 1 {
		t.Fatalf("duplicate file appears in %d inventory rows", duplicateRows)
	}
	if visionItem.Role != "vision_file" || !visionItem.FolderModelInUse || draftItem.Role != "draft_model" || !draftItem.FolderModelInUse {
		t.Fatalf("special model roles = vision:%+v draft:%+v", visionItem, draftItem)
	}
	m.storageHashMu.Lock()
	cachedCount := len(m.storageHashes)
	m.storageHashMu.Unlock()
	w = call(m, http.MethodPost, "/api/manager/storage/duplicates", "secret", struct{}{}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("cached duplicate scan: %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &scan); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := m.queue.get(scan.ID)
		if ok && (current.State == TaskDone || current.State == TaskFailed) {
			scan = current
			break
		}
		time.Sleep(time.Millisecond)
	}
	if scan.State != TaskDone || scan.BytesDone != 0 || scan.BytesTotal != 0 {
		t.Fatalf("cached scan reread model data: %+v", scan)
	}
	m.storageHashMu.Lock()
	if len(m.storageHashes) != cachedCount {
		m.storageHashMu.Unlock()
		t.Fatalf("cache entries changed from %d to %d", cachedCount, len(m.storageHashes))
	}
	m.storageHashMu.Unlock()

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

func TestModelManager_StorageDuplicateScanIsRateLimitedAndCancellable(t *testing.T) {
	disk := t.TempDir()
	for _, name := range []string{"first.gguf", "second.gguf"} {
		path := filepath.Join(disk, name)
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(3 << 20); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if _, err := file.WriteAt([]byte("same-edge"), 0); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if _, err := file.WriteAt([]byte("same-edge"), (3<<20)-9); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{}
	cfg.ModelManager.Enabled = true
	cfg.ModelManager.APIKeys = []string{"secret"}
	cfg.ModelManager.DownloadLimitMBps = 0.1
	cfg.ModelManager.Dirs = []config.ModelManagerDir{{ID: "models", Path: disk}}
	m := New("", "", nil)
	defer m.queue.closePersistence()
	m.Attach(cfg, &fakeRuntime{})
	w := call(m, http.MethodPost, "/api/manager/storage/duplicates", "secret", struct{}{}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start scan: %d %s", w.Code, w.Body)
	}
	var scan Task
	if err := json.Unmarshal(w.Body.Bytes(), &scan); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := m.queue.get(scan.ID)
		if ok && current.State == TaskRunning && current.BytesDone > 0 {
			scan = current
			break
		}
		time.Sleep(time.Millisecond)
	}
	if scan.State != TaskRunning || scan.BytesTotal == 0 || scan.BytesDone == 0 {
		t.Fatalf("scan did not report progress: %+v", scan)
	}
	w = call(m, http.MethodPost, "/api/manager/tasks/"+scan.ID+"/cancel", "secret", struct{}{}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("cancel scan: %d %s", w.Code, w.Body)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := m.queue.get(scan.ID)
		if ok && current.State == TaskCancelled {
			return
		}
		time.Sleep(time.Millisecond)
	}
	current, _ := m.queue.get(scan.ID)
	t.Fatalf("scan did not cancel: %+v", current)
}

func TestModelManager_StorageDeleteRevalidatesEveryCandidate(t *testing.T) {
	makeManager := func(t *testing.T, files ...string) (*Manager, string) {
		t.Helper()
		disk := t.TempDir()
		for i, name := range files {
			if err := os.WriteFile(filepath.Join(disk, name), []byte(fmt.Sprintf("model-%d-data", i)), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cfg := config.Config{ModelManager: config.ModelManagerConfig{Enabled: true, APIKeys: []string{"secret"}, Dirs: []config.ModelManagerDir{{ID: "models", Path: disk}}}}
		m := New("", "", nil)
		m.Attach(cfg, &fakeRuntime{})
		t.Cleanup(m.queue.closePersistence)
		return m, disk
	}
	find := func(t *testing.T, m *Manager, paths ...string) []StorageItem {
		t.Helper()
		w := call(m, http.MethodGet, "/api/manager/storage/leftovers", "secret", nil, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("list leftovers: %d %s", w.Code, w.Body)
		}
		var response struct {
			Items []StorageItem `json:"items"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		var selected []StorageItem
		for _, path := range paths {
			index := slices.IndexFunc(response.Items, func(item StorageItem) bool { return item.Path == path })
			if index < 0 {
				t.Fatalf("leftover not found: %s (%+v)", path, response.Items)
			}
			selected = append(selected, response.Items[index])
		}
		return selected
	}
	startBlocked := func(t *testing.T, m *Manager, items []StorageItem) Task {
		t.Helper()
		m.queue.mu.Lock()
		m.queue.diskRunning = true
		m.queue.mu.Unlock()
		ids := make([]string, len(items))
		for i, item := range items {
			ids[i] = item.Identity
		}
		w := call(m, http.MethodPost, "/api/manager/storage/delete", "secret", storageDeleteRequest{Identities: ids}, nil)
		if w.Code != http.StatusAccepted {
			t.Fatalf("enqueue deletion: %d %s", w.Code, w.Body)
		}
		var task Task
		if err := json.Unmarshal(w.Body.Bytes(), &task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	finishBlocked := func(t *testing.T, m *Manager, task Task) Task {
		t.Helper()
		m.queue.mu.Lock()
		m.queue.diskRunning = false
		m.queue.mu.Unlock()
		m.queue.signalDispatch()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			current, ok := m.queue.get(task.ID)
			if ok && current.State == TaskDone {
				return current
			}
			if ok && (current.State == TaskFailed || current.State == TaskCancelled) {
				t.Fatalf("delete task: %+v", current)
			}
			time.Sleep(time.Millisecond)
		}
		current, _ := m.queue.get(task.ID)
		t.Fatalf("delete task did not finish: %+v", current)
		return Task{}
	}
	if m, _ := makeManager(t, "auth.gguf"); call(m, http.MethodPost, "/api/manager/storage/delete", "", storageDeleteRequest{Identities: []string{"x"}}, nil).Code != http.StatusUnauthorized {
		t.Fatal("unauthenticated delete was not rejected")
	}

	t.Run("file becomes used after search", func(t *testing.T) {
		m, disk := makeManager(t, "use-later.gguf")
		path := filepath.Join(disk, "use-later.gguf")
		task := startBlocked(t, m, find(t, m, path))
		cfg, _ := m.state()
		cfg.Models = map[string]config.ModelConfig{"late": {Cmd: "/bin/true --port ${PORT} --model " + path}}
		m.Attach(cfg, &fakeRuntime{})
		finishBlocked(t, m, task)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("newly used file was removed: %v", err)
		}
	})
	t.Run("same-name replacement survives", func(t *testing.T) {
		m, disk := makeManager(t, "replace.gguf")
		path := filepath.Join(disk, "replace.gguf")
		task := startBlocked(t, m, find(t, m, path))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("replacement with a different size"), 0600); err != nil {
			t.Fatal(err)
		}
		finishBlocked(t, m, task)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("replacement was removed: %v", err)
		}
	})
	t.Run("symlink substitution survives", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink permissions vary on Windows")
		}
		m, disk := makeManager(t, "link-target.gguf", "link.gguf")
		path := filepath.Join(disk, "link.gguf")
		outside := filepath.Join(t.TempDir(), "outside.gguf")
		if err := os.WriteFile(outside, []byte("outside data"), 0600); err != nil {
			t.Fatal(err)
		}
		task := startBlocked(t, m, find(t, m, path))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, path); err != nil {
			t.Fatal(err)
		}
		finishBlocked(t, m, task)
		if _, err := os.Stat(outside); err != nil {
			t.Fatalf("symlink target was removed: %v", err)
		}
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("substitute symlink changed: %v", err)
		}
	})
	t.Run("active download part survives", func(t *testing.T) {
		m, disk := makeManager(t, "download.gguf")
		path := filepath.Join(disk, "download.gguf")
		part := partialPath(path, "https://example.test/download.gguf")
		if err := os.Rename(path, part); err != nil {
			t.Fatal(err)
		}
		item := find(t, m, part)[0]
		task := startBlocked(t, m, []StorageItem{item})
		m.queue.mu.Lock()
		m.queue.tasks["new-active-download"] = &Task{ID: "new-active-download", Kind: "download", State: TaskInterrupted, Resume: &DownloadResume{Files: []DownloadPart{{Dest: path, URL: "https://example.test/download.gguf"}}}}
		m.queue.order = append(m.queue.order, "new-active-download")
		m.queue.mu.Unlock()
		finishBlocked(t, m, task)
		if _, err := os.Stat(part); err != nil {
			t.Fatalf("active download part was removed: %v", err)
		}
	})
	t.Run("selecting both duplicate copies keeps one", func(t *testing.T) {
		m, disk := makeManager(t, "a.gguf", "b.gguf")
		a, b := filepath.Join(disk, "a.gguf"), filepath.Join(disk, "b.gguf")
		if err := os.WriteFile(b, []byte("model-0-data"), 0600); err != nil {
			t.Fatal(err)
		}
		fa, _ := storageFileAt(a)
		fb, _ := storageFileAt(b)
		m.cacheStorageHash(fa, storageHashResult{SHA256: "identical"})
		m.cacheStorageHash(fb, storageHashResult{SHA256: "identical"})
		items := find(t, m, a, b)
		task := startBlocked(t, m, items)
		finishBlocked(t, m, task)
		remaining := 0
		for _, path := range []string{a, b} {
			if _, err := os.Stat(path); err == nil {
				remaining++
			}
		}
		if remaining != 1 {
			t.Fatalf("remaining duplicate files = %d, want one", remaining)
		}
	})
}

func TestModelManager_StorageDeleteChecksMemoryConfigAndDiskConfig(t *testing.T) {
	disk, configDir := t.TempDir(), t.TempDir()
	modelPath := filepath.Join(disk, "active-after-search.gguf")
	if err := os.WriteFile(modelPath, []byte("model weights"), 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.yaml")
	raw := fmt.Sprintf("modelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs:\n    - {id: models, path: %q}\n", disk)
	if err := os.WriteFile(configPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	m := New(configPath, "", nil)
	defer m.queue.closePersistence()
	m.Attach(cfg, &fakeRuntime{})
	w := call(m, http.MethodGet, "/api/manager/storage/leftovers", "secret", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("initial inventory: %d %s", w.Code, w.Body)
	}
	var response struct {
		Items []StorageItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(response.Items, func(item StorageItem) bool { return item.Path == modelPath })
	if index < 0 {
		t.Fatalf("candidate missing from initial inventory: %+v", response.Items)
	}
	item := response.Items[index]
	m.queue.mu.Lock()
	m.queue.diskRunning = true
	m.queue.mu.Unlock()
	w = call(m, http.MethodPost, "/api/manager/storage/delete", "secret", storageDeleteRequest{Identities: []string{item.Identity}}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("enqueue deletion: %d %s", w.Code, w.Body)
	}
	var task Task
	if err := json.Unmarshal(w.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	// This model exists only in the live in-memory config; disk still lacks it.
	cfg.Models = map[string]config.ModelConfig{"active": {Cmd: "/bin/true --port ${PORT} --model " + modelPath}}
	m.Attach(cfg, &fakeRuntime{})
	m.queue.mu.Lock()
	m.queue.diskRunning = false
	m.queue.mu.Unlock()
	m.queue.signalDispatch()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, exists := m.queue.get(task.ID)
		if exists && current.State == TaskDone {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if current, _ := m.queue.get(task.ID); current.State != TaskDone {
		t.Fatalf("deletion task did not finish: %+v", current)
	}
	if _, err := os.Stat(modelPath); err != nil {
		t.Fatalf("model active only in memory was removed: %v", err)
	}
	if got := call(m, http.MethodGet, "/api/manager/storage/leftovers", "secret", nil, nil).Code; got != http.StatusOK {
		t.Fatalf("inventory after in-memory model registration: %d", got)
	}
}

type cancelAfterStorageDeleteAudit struct {
	queue  *taskQueue
	taskID string
	once   sync.Once
}

func (l *cancelAfterStorageDeleteAudit) Infof(format string, args ...any) {
	if strings.Contains(fmt.Sprintf(format, args...), "model manager: storage-delete by") {
		l.once.Do(func() { l.queue.cancel(l.taskID) })
	}
}

func (*cancelAfterStorageDeleteAudit) Warnf(string, ...any) {}

func TestModelManager_StorageDeleteAuditsBeforeCancellation(t *testing.T) {
	disk, auditDir := t.TempDir(), t.TempDir()
	first, second := filepath.Join(disk, "a.gguf"), filepath.Join(disk, "b.gguf")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, []byte(filepath.Base(path)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	auditPath := filepath.Join(auditDir, "audit.jsonl")
	cfg := config.Config{ModelManager: config.ModelManagerConfig{Enabled: true, APIKeys: []string{"secret"}, AuditLog: auditPath, Dirs: []config.ModelManagerDir{{ID: "models", Path: disk}}}}
	m := New("", "", nil)
	defer m.queue.closePersistence()
	m.Attach(cfg, &fakeRuntime{})
	w := call(m, http.MethodGet, "/api/manager/storage/leftovers", "secret", nil, nil)
	var response struct {
		Items []StorageItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, 2)
	for _, item := range response.Items {
		if item.Path == first || item.Path == second {
			ids = append(ids, item.Identity)
		}
	}
	if len(ids) != 2 {
		t.Fatalf("initial candidates = %d, want two: %+v", len(ids), response.Items)
	}
	m.queue.mu.Lock()
	m.queue.diskRunning = true
	m.queue.mu.Unlock()
	w = call(m, http.MethodPost, "/api/manager/storage/delete", "secret", storageDeleteRequest{Identities: ids}, nil)
	var task Task
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &task) != nil {
		t.Fatalf("enqueue: %d %s", w.Code, w.Body)
	}
	logger := &cancelAfterStorageDeleteAudit{queue: m.queue, taskID: task.ID}
	m.SetLogger(logger)
	m.queue.mu.Lock()
	m.queue.diskRunning = false
	m.queue.mu.Unlock()
	m.queue.signalDispatch()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := m.queue.get(task.ID)
		if ok && current.State == TaskCancelled {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if current, _ := m.queue.get(task.ID); current.State != TaskCancelled {
		t.Fatalf("task was not cancelled after first audited removal: %+v", current)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("first file was not deleted before cancellation: %v", err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatalf("second file should remain after cancellation: %v", err)
	}
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var deleted int
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var entry struct {
			Action string `json:"action"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Action == "storage-delete" {
			deleted++
		}
	}
	if deleted != 1 {
		t.Fatalf("audited deleted files = %d, want one; log: %s", deleted, data)
	}
}

func TestModelManager_StorageDeleteRequiresEveryCompleteShard(t *testing.T) {
	disk := t.TempDir()
	paths := []string{
		filepath.Join(disk, "weights-00001-of-00002.gguf"),
		filepath.Join(disk, "weights-00002-of-00002.gguf"),
	}
	for i, path := range paths {
		if err := os.WriteFile(path, []byte{byte(i + 1)}, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{ModelManager: config.ModelManagerConfig{Enabled: true, APIKeys: []string{"secret"}, Dirs: []config.ModelManagerDir{{ID: "models", Path: disk}}}}
	m := New("", "", nil)
	defer m.queue.closePersistence()
	m.Attach(cfg, &fakeRuntime{})
	w := call(m, http.MethodGet, "/api/manager/storage/leftovers", "secret", nil, nil)
	var response struct {
		Items []StorageItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	var shards []StorageItem
	for _, item := range response.Items {
		if item.Group != "" {
			shards = append(shards, item)
		}
	}
	if len(shards) != 2 || shards[0].Group != shards[1].Group {
		t.Fatalf("complete shard rows lack a shared group: %+v", shards)
	}
	w = call(m, http.MethodPost, "/api/manager/storage/delete", "secret", storageDeleteRequest{Identities: []string{shards[0].Identity}}, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("partial shard deletion status = %d, want conflict: %s", w.Code, w.Body)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("partial deletion changed %s: %v", path, err)
		}
	}
}
