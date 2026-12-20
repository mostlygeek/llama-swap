package modelmanager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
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
	Kind           string    `json:"kind"`
	Path           string    `json:"path"`
	Size           int64     `json:"size"`
	ModifiedAt     time.Time `json:"modifiedAt"`
	Reason         string    `json:"reason"`
	Identity       string    `json:"identity"`
	DuplicateOf    string    `json:"duplicateOf,omitempty"`
	DuplicateInUse bool      `json:"duplicateInUse,omitempty"`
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
				if strings.Contains(entry.Name(), ".manager-") && strings.HasSuffix(entry.Name(), ".tmp") {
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
	add := func(file storageFile, kind, reason, duplicateOf string) {
		if usedID[file.id] {
			return
		}
		items = append(items, StorageItem{Kind: kind, Path: file.path, Size: file.info.Size(), ModifiedAt: file.info.ModTime(), Reason: reason, Identity: storageIdentity(file), DuplicateOf: duplicateOf})
	}
	byPath := make(map[string]storageFile, len(files))
	for _, file := range files {
		byPath[filepath.Clean(file.path)] = file
	}
	for _, part := range m.orphanParts(cfg) {
		if file, ok := byPath[filepath.Clean(part.Path)]; ok {
			add(file, "partial_download", "Descarga parcial sin una tarea activa que la use.", "")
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
	for _, group := range groups {
		completeGroup := group.expected > 0
		for index := 1; index <= group.expected; index++ {
			if !group.indices[index] {
				completeGroup = false
				break
			}
		}
		if !completeGroup {
			for _, file := range group.files {
				add(file, "incomplete_model", "Este modelo dividido no tiene todas sus partes.", "")
			}
			continue
		}
		for _, file := range group.files {
			complete[file.id] = true
		}
	}
	for _, file := range ggufs {
		if complete[file.id] && !usedID[file.id] {
			add(file, "unused_model", "Modelo completo sin una entrada que lo use en la configuración.", "")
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
			add(file, "config_backup", "Copia antigua: está fuera de las 10 más recientes y tiene más de 7 días.", "")
		}
	}
	for _, file := range files {
		name := filepath.Base(file.path)
		if strings.Contains(name, ".manager-") && strings.HasSuffix(name, ".tmp") {
			add(file, "manager_temp", "Temporal abandonado creado por Model Manager.", "")
		}
	}

	// Report exact duplicates only after matching file sizes and hashes. The
	// hash pass is limited to model and model-asset formats.
	bySize := map[int64][]storageFile{}
	for _, file := range files {
		if modelStorageFile(file.path) {
			bySize[file.info.Size()] = append(bySize[file.info.Size()], file)
		}
	}
	for _, sameSize := range bySize {
		if len(sameSize) < 2 {
			continue
		}
		hashes := map[string][]storageFile{}
		for _, file := range sameSize {
			if ctx.Err() != nil {
				return items
			}
			hash, err := hashStorageFile(ctx, file.path)
			if err == nil {
				hashes[hash] = append(hashes[hash], file)
			}
		}
		for _, duplicates := range hashes {
			if len(duplicates) < 2 {
				continue
			}
			sort.Slice(duplicates, func(i, j int) bool { return duplicates[i].path < duplicates[j].path })
			primary := duplicates[0]
			for _, file := range duplicates {
				if usedID[file.id] {
					primary = file
					break
				}
			}
			for _, file := range duplicates {
				if file.id != primary.id && !usedID[file.id] {
					inUse := usedID[primary.id]
					reason := "Contenido idéntico a otro fichero; referencia: " + primary.path + "."
					if inUse {
						reason = "Contenido idéntico a un fichero que está en uso: " + primary.path + "."
					}
					add(file, "duplicate", reason, primary.path)
					items[len(items)-1].DuplicateInUse = inUse
				}
			}
		}
	}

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
					items = append(items, StorageItem{Kind: "manager_temp", Path: path, Size: file.info.Size(), ModifiedAt: file.info.ModTime(), Reason: "Carpeta de descarga vacía con estructura owner/repo de Model Manager.", Identity: storageIdentity(file)})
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
		canRetry := task.State == TaskFailed && (task.Resume != nil || task.Kind == "move" && task.MoveSourceDir != "" && task.MoveTargetDir != "")
		canRetry = canRetry || task.State == TaskCancelled && task.Resume != nil
		if task.State != TaskQueued && task.State != TaskRunning && task.State != TaskPaused && task.State != TaskInterrupted && !canRetry {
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

func modelStorageFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".gguf", ".safetensors", ".bin", ".pt", ".pth", ".model", ".ckpt", ".onnx":
		return true
	default:
		return false
	}
}

func hashStorageFile(ctx context.Context, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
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
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", readErr
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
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
