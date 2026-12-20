package modelmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

type StorageDevice struct {
	Identity          string   `json:"identity"`
	Paths             []string `json:"paths"`
	TotalBytes        int64    `json:"totalBytes"`
	FreeBytes         int64    `json:"freeBytes"`
	InUseBytes        int64    `json:"inUseBytes"`
	UnconfiguredBytes int64    `json:"unconfiguredBytes"`
	LeftoverBytes     int64    `json:"leftoverBytes"`
	OtherBytes        int64    `json:"otherBytes"`
	Error             string   `json:"error,omitempty"`
}

type StorageItem struct {
	Kind             string    `json:"kind"`
	Path             string    `json:"path"`
	Size             int64     `json:"size"`
	ModifiedAt       time.Time `json:"modifiedAt"`
	Identity         string    `json:"identity"`
	DuplicateOf      string    `json:"duplicateOf,omitempty"`
	DuplicateInUse   bool      `json:"duplicateInUse,omitempty"`
	Role             string    `json:"role,omitempty"`
	FolderModelInUse bool      `json:"folderModelInUse,omitempty"`
	Group            string    `json:"group,omitempty"`
}

type storageFile struct {
	path string
	info os.FileInfo
	id   fileIdentity
	dev  string
}

type storageSnapshot struct {
	files []storageFile
	items []StorageItem
}

type storageHashResult struct {
	Sample string
	SHA256 string
}

type StorageDuplicate struct {
	Path        string `json:"path"`
	DuplicateOf string `json:"duplicateOf"`
	Size        int64  `json:"size"`
	Identity    string `json:"identity"`
	InUse       bool   `json:"inUse"`
}

type storageDeleteRequest struct {
	Identities []string `json:"identities"`
}

type storageDeleteEntry struct {
	Identity string `json:"identity"`
	Path     string `json:"path"`
	Status   string `json:"status"`
	Code     string `json:"code,omitempty"`
}

func filesystemID(info os.FileInfo, fallback string) string {
	v := reflect.ValueOf(info.Sys())
	if v.IsValid() && v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.IsValid() && v.Kind() == reflect.Struct {
		if field := v.FieldByName("Dev"); field.IsValid() {
			return "dev:" + fmt.Sprint(field.Interface())
		}
		volume := v.FieldByName("VolumeSerialNumber")
		if volume.IsValid() {
			return "volume:" + fmt.Sprint(volume.Interface())
		}
	}
	return "path:" + filepath.Clean(fallback)
}

func storageFileAt(path string) (storageFile, error) {
	info, err := os.Stat(path)
	if err != nil {
		return storageFile{}, err
	}
	return storageFile{path: path, info: info, id: identityOf(path, info), dev: filesystemID(info, path)}, nil
}

func storageIdentity(file storageFile) string {
	return fmt.Sprintf("%s:%s:size:%d:mtime:%d", file.dev, file.id, file.info.Size(), file.info.ModTime().UnixNano())
}

func (m *Manager) storageSnapshot(ctx context.Context, cfg config.Config) storageSnapshot {
	var result storageSnapshot
	seen := map[fileIdentity]bool{}
	addFile := func(path string) {
		linkInfo, err := os.Lstat(path)
		if err != nil || !linkInfo.Mode().IsRegular() {
			return
		}
		file, err := storageFileAt(path)
		if err != nil || !file.info.Mode().IsRegular() || seen[file.id] {
			return
		}
		seen[file.id] = true
		result.files = append(result.files, file)
	}
	for _, dir := range cfg.ModelManager.Dirs {
		root, err := filepath.EvalSymlinks(dir.Path)
		if err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				return filepath.SkipAll
			}
			if walkErr != nil {
				return nil
			}
			if entry.Type().IsRegular() {
				addFile(path)
			}
			return nil
		})
	}
	if m.configPath != "" {
		backups, _ := filepath.Glob(m.configPath + ".bak-manager-*")
		for _, path := range backups {
			addFile(path)
		}
	}
	if m.configPath != "" {
		configDir := filepath.Dir(m.configPath)
		if entries, err := os.ReadDir(configDir); err == nil {
			for _, entry := range entries {
				if managerTempName(entry.Name()) {
					addFile(filepath.Join(configDir, entry.Name()))
				}
			}
		}
		addFile(m.queue.storagePath)
	}
	sort.Slice(result.files, func(i, j int) bool { return result.files[i].path < result.files[j].path })
	result.items = m.storageItems(ctx, cfg, result.files)
	return result
}

func (m *Manager) storageConfigs() ([]config.Config, error) {
	cfg, _ := m.state()
	configs := []config.Config{cfg}
	if m.configPath == "" && m.configDir == "" {
		return configs, nil
	}
	diskCfg, err := config.LoadConfigSources(m.configPath, m.configDir)
	if err != nil {
		return nil, err
	}
	configs = append(configs, diskCfg)
	return configs, nil
}

func combinedStorageConfig(configs []config.Config) config.Config {
	if len(configs) == 0 {
		return config.Config{}
	}
	combined := configs[0]
	combined.Models = make(map[string]config.ModelConfig)
	combined.ModelManager.Dirs = nil
	seenDirs := map[string]bool{}
	for i, cfg := range configs {
		for id, model := range cfg.Models {
			combined.Models[fmt.Sprintf("storage-%d-%s", i, id)] = model
		}
		for _, dir := range cfg.ModelManager.Dirs {
			key := filepath.Clean(dir.Path)
			if !seenDirs[key] {
				seenDirs[key] = true
				combined.ModelManager.Dirs = append(combined.ModelManager.Dirs, dir)
			}
		}
	}
	return combined
}

func (m *Manager) storageSnapshotForConfigs(ctx context.Context, configs []config.Config) storageSnapshot {
	return m.storageSnapshot(ctx, combinedStorageConfig(configs))
}

func (m *Manager) storageItems(ctx context.Context, cfg config.Config, files []storageFile) []StorageItem {
	used, uncertain := filesInUse(cfg)
	usedID := map[fileIdentity]bool{}
	for id := range used {
		usedID[id] = true
	}
	for _, path := range uncertain {
		if file, err := storageFileAt(path); err == nil {
			usedID[file.id] = true
		}
	}
	for id := range m.activeTaskFileIDs(cfg) {
		usedID[id] = true
	}
	for id := range openFileIdentities() {
		usedID[id] = true
	}

	var items []StorageItem
	itemIndex := map[fileIdentity]int{}
	groupIDs := map[fileIdentity]string{}
	add := func(file storageFile, kind, duplicateOf string, duplicateInUse bool) {
		if usedID[file.id] {
			return
		}
		if index, exists := itemIndex[file.id]; exists {
			if duplicateOf != "" {
				items[index].DuplicateOf = duplicateOf
				items[index].DuplicateInUse = duplicateInUse
			}
			return
		}
		item := StorageItem{Kind: kind, Path: file.path, Size: file.info.Size(), ModifiedAt: file.info.ModTime(), Identity: storageIdentity(file), DuplicateOf: duplicateOf, Group: groupIDs[file.id]}
		if modelStorageFile(file.path) {
			item.Role = storageModelRole(file.path)
			item.FolderModelInUse = folderHasModelInUse(file, files, usedID)
		}
		items = append(items, item)
		itemIndex[file.id] = len(items) - 1
	}
	byPath := make(map[string]storageFile, len(files))
	for _, file := range files {
		byPath[filepath.Clean(file.path)] = file
	}
	for _, part := range m.orphanParts(cfg) {
		if file, ok := byPath[filepath.Clean(part.Path)]; ok {
			add(file, "partial_download", "", false)
		}
	}

	ggufs := make([]storageFile, 0)
	for _, file := range files {
		if strings.EqualFold(filepath.Ext(file.path), ".gguf") {
			ggufs = append(ggufs, file)
		}
	}
	type shardGroup struct {
		files    []storageFile
		expected int
		indices  map[int]bool
	}
	groups := map[string]*shardGroup{}
	complete := map[fileIdentity]bool{}
	for _, file := range ggufs {
		match := shardRe.FindStringSubmatch(filepath.Base(file.path))
		if match == nil {
			complete[file.id] = true
			continue
		}
		groupName := shardRe.ReplaceAllString(filepath.Base(file.path), "$3")
		key := filepath.Dir(file.path) + string(filepath.Separator) + groupName
		group := groups[key]
		if group == nil {
			expected, _ := strconv.Atoi(match[2])
			group = &shardGroup{expected: expected, indices: map[int]bool{}}
			groups[key] = group
		}
		index, _ := strconv.Atoi(match[1])
		group.indices[index] = true
		group.files = append(group.files, file)
	}
	for key, group := range groups {
		for _, file := range group.files {
			groupIDs[file.id] = key
		}
		completeGroup := group.expected > 0
		for index := 1; index <= group.expected; index++ {
			if !group.indices[index] {
				completeGroup = false
				break
			}
		}
		if !completeGroup {
			for _, file := range group.files {
				add(file, "incomplete_model", "", false)
			}
			continue
		}
		for _, file := range group.files {
			complete[file.id] = true
		}
	}
	for _, file := range ggufs {
		if complete[file.id] && !usedID[file.id] {
			add(file, "unused_model", "", false)
		}
	}

	if m.configPath != "" {
		backups, _ := filepath.Glob(m.configPath + ".bak-manager-*")
		sort.Slice(backups, func(i, j int) bool {
			a, _ := os.Stat(backups[i])
			b, _ := os.Stat(backups[j])
			return a != nil && b != nil && a.ModTime().After(b.ModTime())
		})
		for i, path := range backups {
			file, err := storageFileAt(path)
			if err != nil || i < 10 || time.Since(file.info.ModTime()) <= 7*24*time.Hour {
				continue
			}
			add(file, "config_backup", "", false)
		}
	}
	for _, file := range files {
		if managerTempFile(file) {
			add(file, "manager_temp", "", false)
		}
	}

	m.addCachedStorageDuplicates(files, usedID, add)

	// Empty download hierarchy directories are only recognized at owner/repo
	// depth. Unrecognized directories remain outside the candidate list.
	for _, dir := range cfg.ModelManager.Dirs {
		root, err := filepath.EvalSymlinks(dir.Path)
		if err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if ctx.Err() != nil || walkErr != nil || !entry.IsDir() || path == root {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil || strings.Count(rel, string(filepath.Separator)) != 1 {
				return nil
			}
			if m.storageDirectoryProtected(path, cfg) {
				return nil
			}
			empty := true
			_ = filepath.WalkDir(path, func(childPath string, _ fs.DirEntry, childErr error) error {
				if childErr == nil && childPath != path {
					empty = false
					return filepath.SkipAll
				}
				return childErr
			})
			if empty {
				if file, err := storageFileAt(path); err == nil {
					items = append(items, StorageItem{Kind: "manager_temp", Path: path, Size: file.info.Size(), ModifiedAt: file.info.ModTime(), Identity: storageIdentity(file)})
				}
			}
			return nil
		})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].Kind == items[j].Kind {
			return items[i].Path < items[j].Path
		}
		return items[i].Kind < items[j].Kind
	})
	return items
}

func managerTempName(name string) bool {
	if !strings.HasSuffix(name, ".tmp") {
		return false
	}
	for _, prefix := range []string{".manager-tasks-", ".manager-candidate-", ".manager-write-"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func managerTempFile(file storageFile) bool {
	return managerTempName(filepath.Base(file.path)) && time.Since(file.info.ModTime()) >= time.Hour
}

func (m *Manager) activeTaskFileIDs(cfg config.Config) map[fileIdentity]bool {
	ids := map[fileIdentity]bool{}
	add := func(path string) {
		if path == "" {
			return
		}
		if file, err := storageFileAt(path); err == nil {
			ids[file.id] = true
		}
	}
	for _, task := range m.queue.list() {
		if !storageTaskCanStillUse(task) {
			continue
		}
		if task.Resume != nil {
			for _, part := range task.Resume.Files {
				add(part.Dest)
				add(partialPath(part.Dest, part.URL))
			}
		}
		add(task.Path)
		add(task.MovePath)
		if dir, ok := findDir(cfg.ModelManager, task.MoveSourceDir); ok {
			for _, rel := range task.MoveSourcePaths {
				add(filepath.Join(dir.Path, rel))
			}
		}
		if dir, ok := findDir(cfg.ModelManager, task.MoveTargetDir); ok {
			for _, rel := range append(slices.Clone(task.MovePartPaths), task.MoveInstalledPaths...) {
				add(filepath.Join(dir.Path, rel))
			}
		}
	}
	return ids
}

func storageTaskCanStillUse(task Task) bool {
	if task.State == TaskQueued || task.State == TaskRunning || task.State == TaskPaused || task.State == TaskInterrupted {
		return true
	}
	return task.State == TaskFailed && (task.Resume != nil || task.Kind == "move" && task.MoveSourceDir != "" && task.MoveTargetDir != "") || task.State == TaskCancelled && task.Resume != nil
}

func (m *Manager) storageDirectoryProtected(path string, cfg config.Config) bool {
	path = filepath.Clean(path)
	for _, dir := range cfg.ModelManager.Dirs {
		root, err := filepath.EvalSymlinks(dir.Path)
		if err == nil && filepath.Clean(root) == path {
			return true
		}
	}
	for _, model := range cfg.Models {
		for _, arg := range modelArgs(model) {
			if within(path, arg.abs) == nil || within(arg.abs, path) == nil {
				return true
			}
		}
	}
	for _, task := range m.queue.list() {
		if !storageTaskCanStillUse(task) {
			continue
		}
		var writes []string
		if task.Resume != nil {
			for _, part := range task.Resume.Files {
				writes = append(writes, filepath.Dir(part.Dest))
			}
		}
		if task.Kind == "move" {
			from, fromOK := findDir(cfg.ModelManager, task.MoveSourceDir)
			to, toOK := findDir(cfg.ModelManager, task.MoveTargetDir)
			if fromOK && toOK {
				if root, err := filepath.EvalSymlinks(from.Path); err == nil {
					if rel, err := filepath.Rel(root, task.MovePath); err == nil && filepath.IsLocal(rel) {
						writes = append(writes, filepath.Dir(filepath.Join(to.Path, rel)))
					}
				}
			}
		}
		if dir, ok := findDir(cfg.ModelManager, task.MoveTargetDir); ok {
			for _, rel := range append(slices.Clone(task.MovePartPaths), task.MoveInstalledPaths...) {
				writes = append(writes, filepath.Dir(filepath.Join(dir.Path, rel)))
			}
		}
		for _, destination := range writes {
			destination = filepath.Clean(destination)
			if within(path, destination) == nil {
				return true
			}
		}
	}
	return false
}

func modelStorageFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".gguf", ".safetensors", ".bin", ".pt", ".pth", ".model", ".ckpt", ".onnx":
		return true
	default:
		return false
	}
}

func storageModelRole(path string) string {
	name := strings.ToLower(filepath.Base(path))
	if strings.Contains(name, "mmproj") {
		return "vision_file"
	}
	if strings.Contains(name, "draft") {
		return "draft_model"
	}
	return "model"
}

func storageShardGroup(path string) (string, int, int, bool) {
	match := shardRe.FindStringSubmatch(filepath.Base(path))
	if match == nil {
		return "", 0, 0, false
	}
	index, indexErr := strconv.Atoi(match[1])
	expected, expectedErr := strconv.Atoi(match[2])
	if indexErr != nil || expectedErr != nil || index < 1 || expected < 1 {
		return "", 0, 0, false
	}
	name := shardRe.ReplaceAllString(filepath.Base(path), "$3")
	return filepath.Dir(path) + string(filepath.Separator) + name, index, expected, true
}

func completeStorageShardGroup(files []storageFile, groupID string) bool {
	expected := 0
	indices := map[int]bool{}
	for _, file := range files {
		group, index, count, ok := storageShardGroup(file.path)
		if !ok || group != groupID || (expected != 0 && count != expected) {
			continue
		}
		expected = count
		indices[index] = true
	}
	if expected < 2 || len(indices) != expected {
		return false
	}
	for i := 1; i <= expected; i++ {
		if !indices[i] {
			return false
		}
	}
	return true
}

func folderHasModelInUse(file storageFile, files []storageFile, used map[fileIdentity]bool) bool {
	dir := filepath.Dir(file.path)
	for _, candidate := range files {
		if filepath.Dir(candidate.path) == dir && strings.EqualFold(filepath.Ext(candidate.path), ".gguf") && used[candidate.id] {
			return true
		}
	}
	return false
}

func (m *Manager) cachedStorageHash(file storageFile) (storageHashResult, bool) {
	m.storageHashMu.Lock()
	defer m.storageHashMu.Unlock()
	result, ok := m.storageHashes[storageIdentity(file)]
	return result, ok
}

func (m *Manager) cacheStorageHash(file storageFile, result storageHashResult) {
	m.storageHashMu.Lock()
	defer m.storageHashMu.Unlock()
	if m.storageHashes == nil || len(m.storageHashes) > 50000 {
		m.storageHashes = map[string]storageHashResult{}
	}
	m.storageHashes[storageIdentity(file)] = result
}

func (m *Manager) addCachedStorageDuplicates(files []storageFile, used map[fileIdentity]bool, add func(storageFile, string, string, bool)) {
	bySize := map[int64][]storageFile{}
	for _, file := range files {
		if modelStorageFile(file.path) {
			bySize[file.info.Size()] = append(bySize[file.info.Size()], file)
		}
	}
	for _, sameSize := range bySize {
		byHash := map[string][]storageFile{}
		for _, file := range sameSize {
			if result, ok := m.cachedStorageHash(file); ok && result.SHA256 != "" {
				byHash[result.SHA256] = append(byHash[result.SHA256], file)
			}
		}
		for _, duplicates := range byHash {
			if len(duplicates) < 2 {
				continue
			}
			sort.Slice(duplicates, func(i, j int) bool { return duplicates[i].path < duplicates[j].path })
			primary := duplicates[0]
			for _, file := range duplicates {
				if used[file.id] {
					primary = file
					break
				}
			}
			for _, file := range duplicates {
				if file.id == primary.id || used[file.id] {
					continue
				}
				inUse := used[primary.id]
				add(file, "duplicate", primary.path, inUse)
			}
		}
	}
}

type storageHashRate struct {
	manager *Manager
	task    *Task
	limit   float64
	started time.Time
	done    int64
}

func (r *storageHashRate) addTotal(n int64) {
	r.manager.queue.update(r.task, func(task *Task) { task.BytesTotal += n })
}

func (r *storageHashRate) consume(ctx context.Context, n int64) error {
	r.done += n
	now := time.Now()
	elapsed := now.Sub(r.started).Seconds()
	r.manager.queue.update(r.task, func(task *Task) {
		task.BytesDone = r.done
		if elapsed > 0 {
			task.Speed = float64(r.done) / elapsed
		}
	})
	if r.limit <= 0 {
		return nil
	}
	want := time.Duration(float64(r.done) / (r.limit * 1_000_000) * float64(time.Second))
	if wait := want - time.Since(r.started); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return ctx.Err()
}

func sampleStorageFile(ctx context.Context, path string, rate *storageHashRate) (string, error) {
	before, err := storageFileAt(path)
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	const sampleSize = int64(1 << 20)
	firstSize := min(before.info.Size(), sampleSize)
	lastOffset, lastSize := int64(0), int64(0)
	if before.info.Size() > sampleSize {
		lastOffset = max(before.info.Size()-sampleSize, 0)
		lastSize = min(sampleSize, before.info.Size()-lastOffset)
	}
	h := sha256.New()
	for _, span := range [][2]int64{{0, firstSize}, {lastOffset, lastSize}} {
		if span[1] == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		buf := make([]byte, span[1])
		n, err := f.ReadAt(buf, span[0])
		if err != nil && err != io.EOF || int64(n) != span[1] {
			if err != nil {
				return "", err
			}
			return "", io.ErrUnexpectedEOF
		}
		_, _ = h.Write(buf)
		if err := rate.consume(ctx, int64(n)); err != nil {
			return "", err
		}
	}
	after, err := storageFileAt(path)
	if err != nil || storageIdentity(before) != storageIdentity(after) {
		return "", fmt.Errorf("file changed during duplicate scan: %s", filepath.Base(path))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashStorageFile(ctx context.Context, path string, rate *storageHashRate) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	before, err := file.Stat()
	if err != nil {
		return "", err
	}
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := file.Read(buf)
		if n > 0 {
			if _, err := hash.Write(buf[:n]); err != nil {
				return "", err
			}
			if err := rate.consume(ctx, int64(n)); err != nil {
				return "", err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return "", fmt.Errorf("file changed during duplicate scan: %s", filepath.Base(path))
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (m *Manager) scanStorageDuplicates(ctx context.Context, task *Task, cfg config.Config, files []storageFile) ([]StorageDuplicate, error) {
	bySize := map[int64][]storageFile{}
	for _, file := range files {
		if modelStorageFile(file.path) {
			bySize[file.info.Size()] = append(bySize[file.info.Size()], file)
		}
	}
	rate := &storageHashRate{manager: m, task: task, limit: cfg.ModelManager.DownloadLimitMBps, started: time.Now()}
	for _, group := range bySize {
		if len(group) < 2 {
			continue
		}
		for _, file := range group {
			if _, ok := m.cachedStorageHash(file); !ok {
				sampleBytes := min(file.info.Size(), 1<<20)
				if file.info.Size() > 1<<20 {
					sampleBytes += min(int64(1<<20), file.info.Size()-int64(1<<20))
				}
				rate.addTotal(sampleBytes)
			}
		}
	}
	sampleGroups := map[string][]storageFile{}
	sampleByID := map[fileIdentity]string{}
	for _, group := range bySize {
		if len(group) < 2 {
			continue
		}
		for _, file := range group {
			result, ok := m.cachedStorageHash(file)
			if !ok {
				sample, err := sampleStorageFile(ctx, file.path, rate)
				if err != nil {
					continue
				}
				result.Sample = sample
				m.cacheStorageHash(file, result)
			}
			sampleByID[file.id] = result.Sample
			key := strconv.FormatInt(file.info.Size(), 10) + ":" + result.Sample
			sampleGroups[key] = append(sampleGroups[key], file)
		}
	}
	hashGroups := map[string][]storageFile{}
	for _, group := range bySize {
		for _, file := range group {
			if cached, ok := m.cachedStorageHash(file); ok && cached.SHA256 != "" {
				hashGroups[strconv.FormatInt(file.info.Size(), 10)+":"+cached.SHA256] = append(hashGroups[strconv.FormatInt(file.info.Size(), 10)+":"+cached.SHA256], file)
			}
		}
	}
	for _, candidates := range sampleGroups {
		if len(candidates) < 2 {
			continue
		}
		for _, file := range candidates {
			cached, ok := m.cachedStorageHash(file)
			if ok && cached.SHA256 != "" {
				continue
			}
			rate.addTotal(file.info.Size())
			hash, err := hashStorageFile(ctx, file.path, rate)
			if err != nil {
				continue
			}
			cached.Sample = sampleByID[file.id]
			cached.SHA256 = hash
			m.cacheStorageHash(file, cached)
			hashGroups[strconv.FormatInt(file.info.Size(), 10)+":"+hash] = append(hashGroups[strconv.FormatInt(file.info.Size(), 10)+":"+hash], file)
		}
	}
	used, _ := filesInUse(cfg)
	for id := range m.activeTaskFileIDs(cfg) {
		used[id] = nil
	}
	duplicates := []StorageDuplicate{}
	for _, group := range hashGroups {
		if len(group) < 2 {
			continue
		}
		sort.Slice(group, func(i, j int) bool { return group[i].path < group[j].path })
		primary := group[0]
		for _, file := range group {
			if _, ok := used[file.id]; ok {
				primary = file
				break
			}
		}
		for _, file := range group {
			if file.id == primary.id {
				continue
			}
			_, inUse := used[file.id]
			duplicates = append(duplicates, StorageDuplicate{Path: file.path, DuplicateOf: primary.path, Size: file.info.Size(), Identity: storageIdentity(file), InUse: inUse})
		}
	}
	sort.Slice(duplicates, func(i, j int) bool { return duplicates[i].Path < duplicates[j].Path })
	return duplicates, ctx.Err()
}

func (m *Manager) handleStorageDuplicateScan(w http.ResponseWriter, _ *http.Request, actor string) {
	if m.queue.active("storage-scan") {
		writeErr(w, http.StatusConflict, fmt.Errorf("a duplicate scan is already queued or running"))
		return
	}
	task, err := m.queue.add("storage-scan", "Find exact duplicate model files", actor, func(ctx context.Context, task *Task) (any, error) {
		if err := m.queue.acquireDisk(ctx, task); err != nil {
			return nil, err
		}
		configs, err := m.storageConfigs()
		if err != nil {
			return nil, err
		}
		cfg := combinedStorageConfig(configs)
		snapshot := m.storageSnapshot(ctx, cfg)
		duplicates, err := m.scanStorageDuplicates(ctx, task, cfg, snapshot.files)
		return map[string]any{"duplicates": duplicates}, err
	})
	if err != nil {
		writeQueueErr(w, task, err)
		return
	}
	writeJSON(w, http.StatusAccepted, task)
}

func (m *Manager) storageInventory(ctx context.Context, cfg config.Config) []StorageDevice {
	snapshot := m.storageSnapshot(ctx, cfg)
	devices := map[string]*StorageDevice{}
	devicePath := map[string]string{}
	addDevice := func(path string) {
		info, err := os.Stat(path)
		if err != nil {
			return
		}
		id := filesystemID(info, path)
		devicePath[id] = path
		device := devices[id]
		if device == nil {
			device = &StorageDevice{Identity: id}
			devices[id] = device
		}
	}
	for _, dir := range cfg.ModelManager.Dirs {
		addDevice(dir.Path)
	}
	if m.configPath != "" {
		addDevice(filepath.Dir(m.configPath))
	}
	for _, file := range snapshot.files {
		addDevice(file.path)
	}
	leftovers := map[fileIdentity]bool{}
	unused := map[fileIdentity]bool{}
	for _, item := range snapshot.items {
		if file, err := storageFileAt(item.Path); err == nil {
			if item.Kind == "unused_model" {
				unused[file.id] = true
			} else {
				leftovers[file.id] = true
			}
		}
	}
	usedIDs, _ := filesInUse(cfg)
	for id := range m.activeTaskFileIDs(cfg) {
		usedIDs[id] = nil
	}
	seen := map[string]bool{}
	for _, file := range snapshot.files {
		key := file.dev + ":" + string(file.id)
		if seen[key] {
			continue
		}
		seen[key] = true
		device := devices[file.dev]
		if device == nil {
			device = &StorageDevice{Identity: file.dev}
			devices[file.dev] = device
			devicePath[file.dev] = file.path
		}
		if _, ok := usedIDs[file.id]; ok {
			device.InUseBytes += file.info.Size()
		} else if unused[file.id] {
			device.UnconfiguredBytes += file.info.Size()
		} else if leftovers[file.id] {
			device.LeftoverBytes += file.info.Size()
		}
	}
	for id, device := range devices {
		path := devicePath[id]
		device.Paths = configuredPathsOnDevice(cfg.ModelManager.Dirs, id)
		if m.configPath != "" {
			if info, err := os.Stat(filepath.Dir(m.configPath)); err == nil && filesystemID(info, filepath.Dir(m.configPath)) == id {
				device.Paths = append(device.Paths, filepath.Dir(m.configPath))
				sort.Strings(device.Paths)
				device.Paths = slices.Compact(device.Paths)
			}
		}
		free, total, err := diskSpace(path)
		if err != nil {
			device.Error = err.Error()
			continue
		}
		device.FreeBytes, device.TotalBytes = free, total
		device.OtherBytes = total - free - device.InUseBytes - device.UnconfiguredBytes - device.LeftoverBytes
		if device.OtherBytes < 0 {
			device.OtherBytes = 0
		}
	}
	out := make([]StorageDevice, 0, len(devices))
	for _, device := range devices {
		out = append(out, *device)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Identity < out[j].Identity })
	return out
}

func configuredPathsOnDevice(dirs []config.ModelManagerDir, id string) []string {
	var paths []string
	for _, dir := range dirs {
		if info, err := os.Stat(dir.Path); err == nil && filesystemID(info, dir.Path) == id {
			paths = append(paths, dir.Path)
		}
	}
	sort.Strings(paths)
	return slices.Compact(paths)
}

func (m *Manager) handleStorageDelete(w http.ResponseWriter, r *http.Request, actor string) {
	var req storageDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(req.Identities) == 0 || len(req.Identities) > 256 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("select between 1 and 256 storage items"))
		return
	}
	selected := make(map[string]bool, len(req.Identities))
	for _, id := range req.Identities {
		if id == "" || selected[id] {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("storage identities must be non-empty and unique"))
			return
		}
		selected[id] = true
	}
	configs, err := m.storageConfigs()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("cannot verify active model paths: %w", err))
		return
	}
	cfg := combinedStorageConfig(configs)
	snapshot := m.storageSnapshot(r.Context(), cfg)
	items := make(map[string]StorageItem, len(snapshot.items))
	for _, item := range snapshot.items {
		items[item.Identity] = item
	}
	candidates := make([]StorageItem, 0, len(selected))
	for id := range selected {
		item, ok := items[id]
		if !ok || (item.Kind != "unused_model" && item.Kind != "duplicate" && item.Kind != "partial_download" && item.Kind != "incomplete_model" && item.Kind != "config_backup" && item.Kind != "manager_temp") {
			writeErr(w, http.StatusConflict, fmt.Errorf("storage changed; search again before deleting"))
			return
		}
		candidates = append(candidates, item)
	}
	for _, item := range candidates {
		if item.Group == "" || !completeStorageShardGroup(snapshot.files, item.Group) {
			continue
		}
		for _, file := range snapshot.files {
			group, _, _, ok := storageShardGroup(file.path)
			if ok && group == item.Group && !selected[storageIdentity(file)] {
				writeErr(w, http.StatusConflict, fmt.Errorf("select every part of the complete model before deleting it"))
				return
			}
		}
	}
	// If both rows in a duplicate pair are selected, keep the primary and
	// delete the explicitly selected duplicate.
	keep := map[string]bool{}
	for _, item := range candidates {
		if item.DuplicateOf != "" {
			if primary, err := storageFileAt(item.DuplicateOf); err == nil {
				keep[storageIdentity(primary)] = true
			}
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Path < candidates[j].Path })
	task, err := m.queue.add("delete", "Delete selected storage leftovers", actor, func(ctx context.Context, task *Task) (any, error) {
		if err := m.queue.acquireDisk(ctx, task); err != nil {
			return nil, err
		}
		entries := make([]storageDeleteEntry, 0, len(candidates))
		for i, item := range candidates {
			if err := ctx.Err(); err != nil {
				return map[string]any{"entries": entries}, err
			}
			if keep[item.Identity] {
				entries = append(entries, storageDeleteEntry{Identity: item.Identity, Path: item.Path, Status: "skipped", Code: "duplicate_primary_preserved"})
				m.queue.update(task, func(current *Task) {
					current.BytesDone = int64(i + 1)
					current.BytesTotal = int64(len(candidates))
				})
				continue
			}
			code := m.deleteStorageCandidate(ctx, item)
			status := "skipped"
			if code == "" {
				status = "deleted"
			}
			entries = append(entries, storageDeleteEntry{Identity: item.Identity, Path: item.Path, Status: status, Code: code})
			if status == "deleted" {
				m.audit(actor, "storage-delete", map[string]any{"entry": entries[len(entries)-1]})
			}
			m.queue.update(task, func(current *Task) {
				current.BytesDone = int64(i + 1)
				current.BytesTotal = int64(len(candidates))
			})
		}
		result := map[string]any{"entries": entries}
		m.audit(actor, "storage-delete", result)
		return result, nil
	})
	if err != nil {
		writeQueueErr(w, task, err)
		return
	}
	writeJSON(w, http.StatusAccepted, task)
}

func (m *Manager) deleteStorageCandidate(ctx context.Context, candidate StorageItem) string {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "cancelled"
	}
	configs, err := m.storageConfigs()
	if err != nil {
		return "usage_unverified"
	}
	currentCfg := combinedStorageConfig(configs)
	used := map[fileIdentity][]string{}
	for _, cfg := range configs {
		currentUsed, uncertain := filesInUse(cfg)
		if len(uncertain) != 0 {
			return "usage_unverified"
		}
		for id, models := range currentUsed {
			used[id] = append(used[id], models...)
		}
	}
	snapshot := m.storageSnapshot(ctx, currentCfg)
	present := false
	for _, item := range snapshot.items {
		if item.Path == candidate.Path && item.Identity == candidate.Identity {
			present = true
			break
		}
	}
	if !present {
		return "changed"
	}
	info, err := os.Lstat(candidate.Path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || (!info.Mode().IsRegular() && !(info.IsDir() && candidate.Kind == "manager_temp")) {
		return "changed"
	}
	current := storageFile{path: candidate.Path, info: info, id: identityOf(candidate.Path, info), dev: filesystemID(info, candidate.Path)}
	if storageIdentity(current) != candidate.Identity {
		return "changed"
	}
	if _, inUse := used[current.id]; inUse {
		return "in_use"
	}
	if m.activeTaskFileIDs(currentCfg)[current.id] {
		return "active_task"
	}
	if openFileIdentities()[current.id] {
		return "file_open"
	}
	rootPath, relative, ok := m.storageRootFor(candidate.Path, currentCfg)
	if !ok || relative == "." || !filepath.IsLocal(relative) {
		return "outside_storage_root"
	}
	resolved, err := filepath.EvalSymlinks(rootPath)
	if err != nil || resolved != rootPath {
		return "storage_root_changed"
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return "storage_root_unavailable"
	}
	defer root.Close()
	info, err = root.Lstat(relative)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || (!info.Mode().IsRegular() && !(info.IsDir() && candidate.Kind == "manager_temp")) {
		return "changed"
	}
	actual := storageFile{path: candidate.Path, info: info, id: identityOf(candidate.Path, info), dev: filesystemID(info, candidate.Path)}
	if storageIdentity(actual) != candidate.Identity {
		return "changed"
	}
	if err := ctx.Err(); err != nil {
		return "cancelled"
	}
	if err := root.Remove(relative); err != nil {
		return "remove_failed"
	}
	m.storageHashMu.Lock()
	delete(m.storageHashes, storageIdentity(current))
	m.storageHashMu.Unlock()
	return ""
}

func (m *Manager) storageRootFor(path string, cfg config.Config) (string, string, bool) {
	var best string
	for _, dir := range cfg.ModelManager.Dirs {
		root, err := filepath.EvalSymlinks(dir.Path)
		if err != nil {
			continue
		}
		if _, err := filepath.Rel(root, path); err == nil && within(root, path) == nil && len(root) > len(best) {
			best = root
		}
	}
	if best == "" && m.configPath != "" {
		root, err := filepath.EvalSymlinks(filepath.Dir(m.configPath))
		if err == nil {
			base := filepath.Base(path)
			if strings.HasPrefix(path, m.configPath+".bak-manager-") || managerTempName(base) {
				best = root
			}
		}
	}
	if best == "" {
		return "", "", false
	}
	rel, err := filepath.Rel(best, path)
	return best, rel, err == nil && filepath.IsLocal(rel)
}
