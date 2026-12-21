package modelmanager

// Deleting and moving downloaded models between the configured dirs.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"gopkg.in/yaml.v3"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

type localRequest struct {
	Dir  string `json:"dir"`
	Path string `json:"path"`
	To   string `json:"to"` // move only: target dir id
	// Unregister lets delete also remove the models that use the file.
	Unregister bool     `json:"unregister"`
	Paths      []string `json:"paths,omitempty"`
}

// localModel is a model file set inside one configured dir: path as the
// config refers to it, the resolved dir root and every shard.
type localModel struct {
	dir          config.ModelManagerDir
	root         string
	path         string
	files        []string
	originals    []os.FileInfo
	logicalPaths []string
	size         int64
}

// resolveLocal checks that path is the first file of a model inside dir.
func resolveLocal(mm config.ModelManagerConfig, dirID, path string) (*localModel, error) {
	d, ok := findDir(mm, dirID)
	if !ok {
		return nil, errors.New("unknown dir")
	}
	root, err := filepath.EvalSymlinks(d.Path)
	if err != nil {
		return nil, err
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) || d.Kind != "assets" && !strings.HasSuffix(strings.ToLower(clean), ".gguf") {
		return nil, errors.New("path must be an absolute .gguf path")
	}
	if err := within(filepath.Clean(d.Path), clean); err != nil {
		return nil, err
	}
	files, err := shardPaths(clean)
	if d.Kind == "assets" {
		files, err = []string{clean}, nil
	}
	if err != nil {
		return nil, err
	}
	lm := &localModel{dir: d, root: root, path: clean}
	lm.logicalPaths = slices.Clone(files)
	for i, f := range files {
		resolved, err := filepath.EvalSymlinks(f)
		if err != nil {
			return nil, fmt.Errorf("model file missing: %s", filepath.Base(f))
		}
		cleanResolved := filepath.Clean(resolved)
		if !strings.HasPrefix(cleanResolved, root+string(os.PathSeparator)) && cleanResolved != root {
			return nil, errors.New("path escapes the allowed directory")
		}
		// Moves and deletes act on the resolved files: every shard must keep
		// the name llama.cpp derives from the first one, beside it.
		if filepath.Base(resolved) != filepath.Base(f) || (i > 0 && filepath.Dir(resolved) != filepath.Dir(lm.files[0])) {
			return nil, fmt.Errorf("shard is a link to another file name: %s", filepath.Base(f))
		}
		fi, err := os.Stat(resolved)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("not a regular file: %s", filepath.Base(f))
		}
		lm.files = append(lm.files, resolved)
		lm.originals = append(lm.originals, fi)
		lm.size += fi.Size()
	}
	return lm, nil
}

func resolveMoveSource(mm config.ModelManagerConfig, dirID, path string, recorded []string) (*localModel, error) {
	if len(recorded) == 0 {
		return resolveLocal(mm, dirID, path)
	}
	dir, ok := findDir(mm, dirID)
	if !ok {
		return nil, errors.New("unknown dir")
	}
	root, err := filepath.EvalSymlinks(dir.Path)
	if err != nil {
		return nil, err
	}
	lm := &localModel{dir: dir, root: root, path: filepath.Clean(path)}
	seen := map[fileIdentity]bool{}
	for _, rel := range recorded {
		if !filepath.IsLocal(rel) {
			return nil, errOutside
		}
		candidate := filepath.Join(root, rel)
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil || within(root, resolved) != nil {
			return nil, errors.New("move source changed")
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("move source changed")
		}
		identity := identityOf(resolved, info)
		if seen[identity] {
			continue
		}
		seen[identity] = true
		lm.files = append(lm.files, resolved)
		lm.logicalPaths = append(lm.logicalPaths, candidate)
		lm.originals = append(lm.originals, info)
		lm.size += info.Size()
	}
	if len(lm.files) == 0 {
		return nil, errors.New("move source set is empty")
	}
	return lm, nil
}

func resolveLocalSet(mm config.ModelManagerConfig, dirID, path string, paths []string) (*localModel, error) {
	base, err := resolveLocal(mm, dirID, path)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return base, nil
	}
	if base.dir.Kind != "assets" {
		return nil, errors.New("asset sets require a directory declared with kind: assets")
	}
	set := &localModel{dir: base.dir, root: base.root, path: base.path}
	seen := map[fileIdentity]bool{}
	for _, candidate := range paths {
		item, err := resolveLocal(mm, dirID, candidate)
		if err != nil || item.dir.ID != base.dir.ID {
			return nil, errors.New("asset set must contain regular files from one declared directory")
		}
		for i, file := range item.files {
			identity := identityOf(file, item.originals[i])
			if seen[identity] {
				continue
			}
			seen[identity] = true
			set.files = append(set.files, file)
			set.originals = append(set.originals, item.originals[i])
			set.logicalPaths = append(set.logicalPaths, item.logicalPaths[i])
			set.size += item.originals[i].Size()
		}
	}
	if len(set.files) == 0 || !seen[identityOf(base.files[0], base.originals[0])] {
		return nil, errors.New("asset set must include its selected file")
	}
	return set, nil
}

func modelsUsingLocalModel(cfg config.Config, lm *localModel) ([]string, error) {
	used, uncertain := filesInUse(cfg)
	if len(uncertain) > 0 {
		return nil, fmt.Errorf("cannot verify model usage at %s", uncertain[0])
	}
	users := map[string]bool{}
	for _, file := range lm.files {
		cleanFile := filepath.Clean(file)
		info, err := os.Stat(cleanFile)
		if err != nil {
			return nil, err
		}
		ids := used[identityOf(cleanFile, info)]
		if lm.dir.Kind == "assets" && len(ids) > 1 {
			return nil, fmt.Errorf("asset is shared by models %s", strings.Join(ids, ", "))
		}
		for _, id := range ids {
			users[id] = true
		}
	}
	ids := make([]string, 0, len(users))
	for id := range users {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

func (m *Manager) runningUsers(ids []string) []string {
	_, runtime := m.state()
	if runtime == nil {
		return nil
	}
	running := make(map[string]bool)
	for _, id := range runtime.RunningModels() {
		running[id] = true
	}
	var users []string
	for _, id := range ids {
		if running[id] {
			users = append(users, id)
		}
	}
	return users
}

type runningModelConfigProvider interface {
	RunningModelConfigs() map[string]config.ModelConfig
}

func (m *Manager) runningFileUsers(lm *localModel) ([]string, error) {
	m.mu.RLock()
	runtimes := []Runtime{m.runtime, m.retiring}
	cfg := m.cfg
	m.mu.RUnlock()
	seen := map[string]bool{}
	for _, runtime := range runtimes {
		provider, ok := runtime.(runningModelConfigProvider)
		if !ok {
			continue
		}
		models := provider.RunningModelConfigs()
		if len(models) == 0 {
			continue
		}
		runningCfg := config.Config{ModelManager: cfg.ModelManager, Models: models}
		users, err := modelsUsingLocalModel(runningCfg, lm)
		if err != nil {
			return nil, err
		}
		for _, id := range users {
			seen[id] = true
		}
	}
	users := make([]string, 0, len(seen))
	for id := range seen {
		users = append(users, id)
	}
	slices.Sort(users)
	return users, nil
}

func modelAssetsInDir(model config.ModelConfig, dir config.ModelManagerDir) []string {
	files, _ := modelAssetFiles(model.Cmd, []config.ModelManagerDir{dir})
	root, err := filepath.EvalSymlinks(dir.Path)
	if err != nil {
		return nil
	}
	for i := range files {
		if within(root, files[i]) != nil {
			files[i] = ""
		}
	}
	files = slices.DeleteFunc(files, func(path string) bool { return path == "" })
	slices.Sort(files)
	return slices.Compact(files)
}

func sameFileSet(left, right []string) bool {
	leftIDs, rightIDs := map[fileIdentity]bool{}, map[fileIdentity]bool{}
	for _, path := range left {
		cleanPath := filepath.Clean(path)
		info, err := os.Stat(cleanPath)
		if err != nil {
			return false
		}
		leftIDs[identityOf(cleanPath, info)] = true
	}
	for _, path := range right {
		cleanPath := filepath.Clean(path)
		info, err := os.Stat(cleanPath)
		if err != nil {
			return false
		}
		rightIDs[identityOf(cleanPath, info)] = true
	}
	if len(leftIDs) != len(rightIDs) {
		return false
	}
	for id := range leftIDs {
		if !rightIDs[id] {
			return false
		}
	}
	return true
}

// removeEmptyParents removes now-empty directories from dir up to root,
// stopping at any other configured disk root nested inside it.
func removeEmptyParents(root, dir string, keep []string) {
	cleanDir := filepath.Clean(dir)
	cleanRoot := filepath.Clean(root)
	for cleanDir != cleanRoot && (strings.HasPrefix(cleanDir, cleanRoot+string(os.PathSeparator))) && !slices.Contains(keep, cleanDir) {
		if os.Remove(cleanDir) != nil {
			return
		}
		cleanDir = filepath.Dir(cleanDir)
	}
}

func (m *Manager) handleDelete(w http.ResponseWriter, r *http.Request, actor string) {
	var req localRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	cfg, _ := m.state()
	lm, err := resolveLocalSet(cfg.ModelManager, req.Dir, req.Path, req.Paths)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ids, usageErr := modelsUsingLocalModel(cfg, lm)
	if usageErr != nil {
		writeErr(w, http.StatusConflict, usageErr)
		return
	}
	loadedUsers, usageErr := m.runningFileUsers(lm)
	if usageErr != nil {
		writeErr(w, http.StatusConflict, usageErr)
		return
	}
	ids = append(ids, loadedUsers...)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if running := m.runningUsers(ids); len(running) > 0 {
		writeErr(w, http.StatusConflict, fmt.Errorf("in use by running model(s) %s", strings.Join(running, ", ")))
		return
	}
	if len(ids) == 0 {
		if m.queue.busy() {
			writeErr(w, http.StatusConflict, errors.New("a task is running; retry when it ends"))
			return
		}
		if err := m.removeUnused(r.Context(), lm); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		m.audit(actor, "delete", map[string]any{"path": lm.path, "files": len(lm.files), "bytes": lm.size})
		writeJSON(w, http.StatusOK, map[string]any{"files": len(lm.files), "bytes": lm.size})
		return
	}
	if lm.dir.Kind == "assets" {
		if len(ids) != 1 {
			writeErr(w, http.StatusConflict, fmt.Errorf("asset set spans registered models %s", strings.Join(ids, ", ")))
			return
		}
		if !sameFileSet(lm.files, modelAssetsInDir(cfg.Models[ids[0]], lm.dir)) {
			writeErr(w, http.StatusConflict, errors.New("asset set must include every file used by the registered model in this directory"))
			return
		}
	}
	if !req.Unregister {
		writeErr(w, http.StatusConflict, fmt.Errorf("used by %s", strings.Join(ids, ", ")))
		return
	}
	if m.configPath == "" {
		writeErr(w, http.StatusConflict, errors.New("removing registered models needs -config"))
		return
	}
	// Registered: unregister when idle, then delete, as a task.
	t, err := m.queue.addFor(lm.path, "delete", filepath.Base(lm.path), actor, func(ctx context.Context, t *Task) (any, error) {
		releaseConfig, err := m.waitIdle(ctx, t)
		if err != nil {
			return nil, err
		}
		released := false
		defer func() {
			if !released {
				releaseConfig()
			}
		}()
		backup, err := m.changeConfig(actor, configChange{ctx: ctx, task: t,
			action: "unregister",
			edit: func(raw []byte) ([]byte, error) {
				current, err := m.snapshot(raw)
				if err != nil {
					return nil, err
				}
				if err = lm.unchanged(); err != nil {
					return nil, err
				}
				currentIDs, err := modelsUsingLocalModel(current, lm)
				if err != nil || !slices.Equal(ids, currentIDs) {
					return nil, errors.New("registrations changed while waiting; retry deletion")
				}
				return removeModels(raw, ids)
			},
			check: func(cfg config.Config) error {
				left, err := modelsUsingLocalModel(cfg, lm)
				if err != nil {
					return err
				}
				if len(left) > 0 {
					return fmt.Errorf("still used by %s after the change", strings.Join(left, ", "))
				}
				return nil
			},
			done: func(cfg config.Config) bool {
				left, err := modelsUsingLocalModel(cfg, lm)
				return err == nil && len(left) == 0
			},
			detail: map[string]any{"models": ids, "path": lm.path},
		})
		if err != nil {
			return nil, err
		}
		releaseConfig()
		released = true
		if err := m.queue.acquireDisk(ctx, t); err != nil {
			return nil, err
		}
		if err := m.removeUnused(ctx, lm); err != nil {
			return nil, fmt.Errorf("unregistered %s (backup: %s), but the file was not deleted: %w", strings.Join(ids, ", "), backup, err)
		}
		m.audit(actor, "delete", map[string]any{"path": lm.path, "files": len(lm.files), "bytes": lm.size})
		return map[string]any{"models": ids, "backup": backup}, nil
	})
	if err != nil {
		writeQueueErr(w, t, err)
		return
	}
	writeJSON(w, http.StatusAccepted, t)
}

func (lm *localModel) unchanged() error {
	if root, err := filepath.EvalSymlinks(lm.dir.Path); err != nil || root != lm.root {
		return errors.New("source directory changed")
	}
	// The path the config uses must still lead to the same files: a link
	// retargeted meanwhile would make the config and the files disagree.
	logical := lm.logicalPaths
	if len(logical) == 0 {
		logical, _ = shardPaths(lm.path)
	}
	if len(logical) != len(lm.files) {
		return errors.New("source path changed during task")
	}
	for i, f := range lm.files {
		if now, err := filepath.EvalSymlinks(logical[i]); err != nil || now != f {
			return errors.New("source path now leads to another file: " + filepath.Base(logical[i]))
		}
		cleanF := filepath.Clean(f)
		fi, err := os.Lstat(cleanF)
		if err != nil || !os.SameFile(fi, lm.originals[i]) || fi.Size() != lm.originals[i].Size() || !fi.ModTime().Equal(lm.originals[i].ModTime()) {
			return errors.New("source file changed during task")
		}
	}
	return nil
}
func (lm *localModel) remove(keep []string) error {
	if err := lm.unchanged(); err != nil {
		return err
	}
	for _, f := range lm.files {
		localCache.Delete(f)
		localCache.Delete(lm.path)
		cleanF := filepath.Clean(f)
		if err := os.Remove(cleanF); err != nil {
			return err
		}
	}
	for _, file := range lm.files {
		removeEmptyParents(lm.root, filepath.Dir(file), keep)
	}
	return nil
}

func (m *Manager) handleMove(w http.ResponseWriter, r *http.Request, actor string) {
	var req localRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	cfg, _ := m.state()
	mm := cfg.ModelManager
	src, err := resolveLocal(mm, req.Dir, req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(req.Paths) > 0 {
		if src.dir.Kind != "assets" {
			writeErr(w, http.StatusBadRequest, errors.New("asset-set moves require a directory declared with kind: assets"))
			return
		}
		var setFiles []string
		seen := map[fileIdentity]bool{}
		for _, path := range req.Paths {
			item, err := resolveLocal(mm, req.Dir, path)
			if err != nil || item.dir.ID != src.dir.ID {
				writeErr(w, http.StatusBadRequest, errors.New("asset set must contain regular files from one declared directory"))
				return
			}
			for i, file := range item.files {
				identity := identityOf(file, item.originals[i])
				if !seen[identity] {
					seen[identity] = true
					setFiles = append(setFiles, file)
				}
			}
		}
		if len(setFiles) == 0 {
			writeErr(w, http.StatusBadRequest, errors.New("asset set is empty"))
			return
		}
		src.files, src.originals, src.logicalPaths, src.size = nil, nil, nil, 0
		for _, file := range setFiles {
			cleanFile := filepath.Clean(file)
			info, err := os.Stat(cleanFile)
			if err != nil || !info.Mode().IsRegular() {
				writeErr(w, http.StatusBadRequest, errors.New("asset set changed"))
				return
			}
			src.files = append(src.files, file)
			src.originals = append(src.originals, info)
			src.logicalPaths = append(src.logicalPaths, file)
			src.size += info.Size()
		}
	}
	to, ok := findDir(mm, req.To)
	if !ok || to.ID == src.dir.ID || len(req.Paths) > 0 && to.Kind != "assets" {
		writeErr(w, http.StatusBadRequest, errors.New("choose another dir as target"))
		return
	}
	toRoot, err := filepath.EvalSymlinks(to.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// Same layout below the target root; the config keeps naming the
	// target dir as configured, not its resolved path.
	rel, err := filepath.Rel(src.root, src.files[0])
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	newPath := filepath.Join(filepath.Clean(to.Path), rel)
	if strings.ContainsAny(newPath, "$\r\n") {
		writeErr(w, 400, errors.New("invalid model path"))
		return
	}
	var dests []string
	for _, f := range src.files {
		rel, _ := filepath.Rel(src.root, f)
		dest := filepath.Join(toRoot, rel)
		if err := withinResolved(toRoot, dest); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		cleanDest := filepath.Clean(dest)
		if _, err := os.Lstat(cleanDest); err == nil {
			writeErr(w, http.StatusConflict, fmt.Errorf("already exists in %s: %s", to.ID, rel))
			return
		}
		dests = append(dests, dest)
	}
	free, total, err := diskSpace(existingDir(filepath.Dir(dests[0])))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	margin := int64(float64(total) * mm.FreeMarginPercent / 100)
	if free-src.size < margin {
		writeErr(w, http.StatusInsufficientStorage, fmt.Errorf("not enough space in %s", to.ID))
		return
	}
	ids := registeredBy(cfg, src.path)
	if len(req.Paths) > 0 {
		users, uncertain := filesInUse(cfg)
		if len(uncertain) > 0 {
			writeErr(w, http.StatusConflict, fmt.Errorf("cannot verify asset usage at %s", uncertain[0]))
			return
		}
		idSet := map[string]bool{}
		for _, file := range src.files {
			cleanFile := filepath.Clean(file)
			info, err := os.Stat(cleanFile)
			if err != nil {
				writeErr(w, http.StatusConflict, errors.New("asset set changed"))
				return
			}
			for _, id := range users[identityOf(cleanFile, info)] {
				idSet[id] = true
			}
		}
		if len(idSet) > 1 {
			ids := make([]string, 0, len(idSet))
			for id := range idSet {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			writeErr(w, http.StatusConflict, fmt.Errorf("asset set is shared by models %s", strings.Join(ids, ", ")))
			return
		}
		if len(idSet) == 1 {
			ids = []string{}
			for id := range idSet {
				ids = append(ids, id)
			}
		}
		if len(ids) == 1 {
			if err := ensureNoAssetSymlinks(modelAssetFolders(cfg.Models[ids[0]].Cmd, mm.Dirs)); err != nil {
				writeErr(w, http.StatusConflict, err)
				return
			}
			expected, _ := modelAssetFiles(cfg.Models[ids[0]].Cmd, mm.Dirs)
			expectedSet := map[fileIdentity]bool{}
			requestSet := map[fileIdentity]bool{}
			for _, file := range src.files {
				cleanFile := filepath.Clean(file)
				if info, err := os.Stat(cleanFile); err == nil {
					requestSet[identityOf(cleanFile, info)] = true
				}
			}
			for _, path := range expected {
				if info, err := os.Stat(path); err == nil {
					expectedSet[identityOf(path, info)] = true
				}
			}
			if len(expectedSet) != len(requestSet) {
				writeErr(w, http.StatusBadRequest, errors.New("move must include the complete model asset set"))
				return
			}
			for identity := range requestSet {
				if !expectedSet[identity] {
					writeErr(w, http.StatusBadRequest, errors.New("move must include the complete model asset set"))
					return
				}
			}
		}
	}
	if len(ids) > 0 && m.configPath == "" {
		writeErr(w, http.StatusConflict, errors.New("moving a registered model needs -config"))
		return
	}

	title := fmt.Sprintf("%s · %s → %s", filepath.Base(src.path), src.dir.ID, to.ID)
	diskID, err := diskIdentity(toRoot)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	t, err := m.queue.addDisk(src.path, diskID, free, margin, src.size, "move", title, actor, func(ctx context.Context, t *Task) (any, error) {
		m.queue.update(t, func(t *Task) {
			t.MovePhase = "copying"
			t.MoveSourceDir = req.Dir
			t.MoveTargetDir = req.To
			t.MovePath = req.Path
			t.MoveSourcePaths = make([]string, len(src.files))
			t.MovePartPaths = make([]string, len(dests))
			for i, dest := range dests {
				t.MoveSourcePaths[i], _ = filepath.Rel(src.root, src.files[i])
				rel, _ := filepath.Rel(toRoot, dest)
				t.MovePartPaths[i] = rel + ".part"
			}
		})
		if err := m.queue.flushPersist(); err != nil {
			return nil, fmt.Errorf("could not persist move phase: %w", err)
		}
		current, _ := m.state()
		target, ok := findDir(current.ModelManager, to.ID)
		if !ok || target.Path != to.Path {
			return nil, errors.New("move destination changed")
		}
		var installed []os.FileInfo
		verify := func() error {
			now, err := filepath.EvalSymlinks(target.Path)
			if err != nil || now != toRoot {
				return errors.New("move destination changed")
			}
			for i, want := range installed {
				cleanDest := filepath.Clean(dests[i])
				fi, err := os.Lstat(cleanDest)
				if err != nil || !os.SameFile(fi, want) || fi.Size() != want.Size() || !fi.ModTime().Equal(want.ModTime()) {
					return errors.New("moved file changed or disappeared: " + filepath.Base(dests[i]))
				}
			}
			return src.unchanged()
		}
		if err := verify(); err != nil {
			return nil, err
		}
		root, err := os.OpenRoot(toRoot)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		fresh, err := resolveMoveSource(current.ModelManager, req.Dir, req.Path, t.MoveSourcePaths)
		if err != nil || fresh.size != src.size || !slices.Equal(fresh.files, src.files) {
			return nil, errors.New("move source changed")
		}
		if err := checkSpace(existingDir(filepath.Dir(dests[0])), src.size, current.ModelManager.FreeMarginPercent); err != nil {
			return nil, err
		}
		for _, dest := range dests {
			if withinResolved(toRoot, dest) != nil {
				return nil, errOutside
			}
			cleanDest := filepath.Clean(dest)
			if _, err := os.Lstat(cleanDest); !os.IsNotExist(err) {
				return nil, errors.New("move destination already exists")
			}
		}
		m.queue.update(t, func(t *Task) { t.BytesTotal = src.size })
		var done int64
		var copied []string
		undo := func() {
			for _, d := range copied {
				if err := root.Remove(d); err != nil && !os.IsNotExist(err) {
					m.queue.update(t, func(t *Task) {
						t.Warning = strings.TrimPrefix(t.Warning+"; could not remove copy "+d+": "+err.Error(), "; ")
					})
				}
			}
		}
		for i, f := range src.files {
			m.queue.update(t, func(t *Task) { t.Message = filepath.Base(f) })
			rel, err := filepath.Rel(toRoot, dests[i])
			if err != nil {
				undo()
				return nil, err
			}
			err = copyFile(ctx, root, f, rel, func(n int64) {
				m.queue.update(t, func(t *Task) {
					t.BytesDone = done + n
					t.ReservedBytes = max(src.size-done-n, 0)
				})
			})
			if errors.Is(err, errLinked) {
				copied = append(copied, rel)
			}
			if err != nil {
				undo()
				return nil, err
			}
			copied = append(copied, rel)
			m.queue.updateID(t.ID, func(t *Task) {
				if !slices.Contains(t.MoveInstalledPaths, rel) {
					t.MoveInstalledPaths = append(t.MoveInstalledPaths, rel)
				}
			})
			if err := m.queue.flushPersist(); err != nil {
				undo()
				return nil, fmt.Errorf("could not persist installed move file: %w", err)
			}
			fi, err := root.Lstat(rel)
			if err != nil {
				undo()
				return nil, err
			}
			installed = append(installed, fi)
			done += fi.Size()
		}
		if err := verify(); err != nil {
			undo()
			return nil, err
		}
		if err := m.setMovePhase(t, "switching"); err != nil {
			undo()
			return nil, err
		}
		var backup string
		current, _ = m.state()
		if len(req.Paths) == 0 && !slices.Equal(ids, registeredBy(current, src.path)) {
			return nil, errors.New("registrations changed during move; both copies kept")
		}
		if len(req.Paths) > 0 {
			currentIDs := map[string]bool{}
			for _, file := range src.files {
				users, err := modelsUsingFile(current, file)
				if err != nil {
					return nil, fmt.Errorf("cannot verify model usage; both copies kept: %w", err)
				}
				for _, id := range users {
					currentIDs[id] = true
				}
			}
			if len(currentIDs) != len(ids) {
				return nil, errors.New("asset registrations changed during move; both copies kept")
			}
			for _, id := range ids {
				if !currentIDs[id] {
					return nil, errors.New("asset registrations changed during move; both copies kept")
				}
			}
		}
		if len(ids) > 0 {
			var err error
			mapping := make(map[string]string, len(src.files))
			for _, id := range ids {
				model := current.Models[id]
				for i, old := range src.files {
					if referencesFile(model.Cmd, old) {
						mapping[old] = dests[i]
					}
				}
				for _, folder := range modelAssetFolders(model.Cmd, current.ModelManager.Dirs) {
					if within(src.root, folder) == nil {
						rel, _ := filepath.Rel(src.root, folder)
						mapping[folder] = filepath.Join(filepath.Clean(to.Path), rel)
					}
				}
			}
			if len(mapping) == 0 {
				undo()
				return nil, errors.New("no model asset arguments could be updated")
			}
			if backup, err = m.repointModel(ctx, t, actor, mapping, ids, verify); err != nil {
				if backup == "" {
					undo()
					return nil, err
				}
				return nil, fmt.Errorf("%w; both copies kept, the config now uses %s", err, newPath)
			}
		}
		if err := verify(); err != nil {
			if len(ids) > 0 {
				return nil, fmt.Errorf("%w; source kept, but the config already uses %s", err, newPath)
			}
			undo()
			return nil, err
		}
		if err := m.setMovePhase(t, "removing-source"); err != nil {
			return nil, fmt.Errorf("destination is ready; source kept because move phase was not saved: %w", err)
		}
		// Without a config commit, removing the source is the commit point:
		// a cancellation before it drops the copy, one after it is refused.
		if len(ids) == 0 {
			if err := m.queue.commit(ctx, t); err != nil {
				undo()
				return nil, err
			}
		}
		if err := m.queue.acquireDisk(ctx, t); err != nil {
			return nil, fmt.Errorf("copied, but the source could not be removed: %w", err)
		}
		if err := m.removeUnused(ctx, src); err != nil {
			return nil, fmt.Errorf("copied, but the source could not be removed: %w", err)
		}
		return map[string]any{"path": newPath, "models": ids, "backup": backup}, nil
	})
	if err != nil {
		writeQueueErr(w, t, err)
		return
	}
	m.audit(actor, "move-queued", map[string]any{"path": src.path, "to": newPath, "models": ids})
	writeJSON(w, http.StatusAccepted, t)
}

func (m *Manager) setMovePhase(task *Task, phase string) error {
	if !m.queue.updateID(task.ID, func(t *Task) { t.MovePhase = phase }) {
		return errors.New("move task disappeared before phase transition")
	}
	return m.queue.flushPersist()
}

// repointModel changes complete path arguments in registered model commands
// to newPath once the server is idle.
func (m *Manager) repointModel(ctx context.Context, t *Task, actor string, paths map[string]string, ids []string, verify func() error) (string, error) {
	releaseConfig, err := m.waitIdle(ctx, t)
	if err != nil {
		return "", err
	}
	defer releaseConfig()
	moved := func(cfg config.Config) error {
		for _, id := range ids {
			mc, ok := cfg.Models[id]
			if !ok {
				return fmt.Errorf("model %s disappeared during move", id)
			}
			for oldPath, newPath := range paths {
				if !referencesFile(mc.Cmd, newPath) || referencesFile(mc.Cmd, oldPath) {
					return fmt.Errorf("model %s does not use every new asset path after the move", id)
				}
			}
		}
		return nil
	}
	return m.changeConfig(actor, configChange{ctx: ctx, task: t,
		action: "move-config",
		edit: func(raw []byte) ([]byte, error) {
			if err := verify(); err != nil {
				return nil, err
			}
			var doc yaml.Node
			if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 {
				return nil, errors.New("invalid model configuration")
			}
			models := child(doc.Content[0], "models")
			req := routingRequest{commands: map[string]string{}}
			for _, id := range ids {
				cmd := child(child(models, id), "cmd")
				if cmd == nil || cmd.Kind != yaml.ScalarNode {
					return nil, errors.New("model command is not editable")
				}
				updated := cmd.Value
				for oldPath, newPath := range paths {
					var alts []string
					for _, p := range append(fileArgs(updated, oldPath), oldPath) {
						qp, _ := json.Marshal(p)
						sqp, _ := json.Marshal("'" + p + "'")
						alts = append(alts, regexp.QuoteMeta(launchPath(p)), string(qp), string(sqp), regexp.QuoteMeta(p))
					}
					re := regexp.MustCompile("(^|[[:space:]=,])(?:" + strings.Join(alts, "|") + ")($|[[:space:],])")
					next := re.ReplaceAllString(updated, "${1}"+strings.ReplaceAll(launchPath(newPath), "$", "$$")+"${2}")
					if next == updated {
						return nil, fmt.Errorf("model %s does not have a literal argument for %s", id, oldPath)
					}
					updated = next
				}
				req.commands[id] = updated
			}
			return setRouting(raw, req)
		},
		check: moved,
		// The reload must load the moved commands, not only drop the old path.
		done:   func(cfg config.Config) bool { return moved(cfg) == nil },
		detail: map[string]any{"paths": paths, "models": ids},
	})
}

// copyFile copies src to dst through dst.part, syncing before the rename.
func copyFile(ctx context.Context, root *os.Root, src, dst string, progress func(n int64)) error {
	cleanSrc := filepath.Clean(src)
	in, err := os.Open(cleanSrc)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := root.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	part := dst + ".part"
	out, err := root.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	// One cleanup path: a .part left behind would block the next attempt.
	fail := func(err error) error {
		out.Close()
		if rerr := root.Remove(part); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return fmt.Errorf("%w; %s left behind, remove it before retrying: %v", err, part, rerr)
		}
		return err
	}
	buf := make([]byte, 4<<20)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		k, rerr := in.Read(buf)
		if k > 0 {
			if _, err := out.Write(buf[:k]); err != nil {
				return fail(err)
			}
			n += int64(k)
			progress(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fail(rerr)
		}
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		return fail(err)
	}
	if fi, err := os.Stat(cleanSrc); err != nil || fi.Size() != n {
		return fail(errors.New("copy is incomplete"))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	linked, err := install(root, part, dst)
	if err != nil {
		return fail(err)
	}
	if !linked {
		return nil
	}
	if err := root.Remove(part); err != nil {
		return fmt.Errorf("%w; %s left behind: %v", errLinked, part, err)
	}
	return nil
}

// errLinked marks a copy that was installed even though it returned an error.
var errLinked = errors.New("copy installed")

func (m *Manager) removeUnused(ctx context.Context, lm *localModel) error {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	cfg, _ := m.state()
	users, err := modelsUsingLocalModel(cfg, lm)
	if err != nil {
		return err
	}
	if len(users) != 0 {
		return errors.New("model registered while task was running")
	}
	running, err := m.runningFileUsers(lm)
	if err != nil {
		return err
	}
	if len(running) != 0 {
		return fmt.Errorf("in use by running model(s) %s", strings.Join(running, ", "))
	}
	if m.configPath != "" || m.configDir != "" {
		onDisk, err := config.LoadConfigSources(m.configPath, m.configDir)
		if err != nil {
			return err
		}
		users, err := modelsUsingLocalModel(onDisk, lm)
		if err != nil {
			return err
		}
		if len(users) != 0 {
			return errors.New("model is still registered on disk")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var keep []string
	for _, d := range cfg.ModelManager.Dirs {
		if r, err := filepath.EvalSymlinks(d.Path); err == nil {
			keep = append(keep, r)
		}
	}
	return lm.remove(keep)
}
