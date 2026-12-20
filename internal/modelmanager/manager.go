// Package modelmanager is llama-swap's built-in model manager: Hugging Face
// search, GGUF memory estimates read from remote headers, resumable downloads
// into allow-listed directories, and registration of a downloaded model from a
// config template followed by a hot reload.
//
// Its API is closed unless modelManager.enabled is set together with at
// least one modelManager.apiKeys entry, accepts only same-origin browser
// requests and never takes a free-form command.
package modelmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
)

// Runtime is what the manager needs from the active server.
type Runtime interface {
	RunningModels() []string
	InflightCount() int
}

type idleUnloader interface{ UnloadModelsWhenIdle([]string) error }

type Manager struct {
	configPath string
	configDir  string
	reload     func()
	log        Logger

	mu         sync.RWMutex
	cfg        config.Config
	runtime    Runtime
	retiring   Runtime
	generation uint64
	authMu     sync.Mutex
	failures   map[string]authWindow

	applyMu         sync.Mutex
	configTaskSem   chan struct{}
	configTaskOwner atomic.Pointer[Task]
	auditMu         sync.Mutex
	hf              *hfClient
	queue           *taskQueue

	cacheMu sync.Mutex
	headers map[string]*ggufHeader

	storageHashMu sync.Mutex
	storageHashes map[string]storageHashResult

	hardware *hw.HardwareSnapshot
	startup  Startup
	memTotal uint64 // bytes the OS reports as total memory
}

type OrphanPart struct {
	Path      string `json:"path"`
	Dir       string `json:"dir"`
	Size      int64  `json:"size"`
	TaskID    string `json:"taskId,omitempty"`
	Resumable bool   `json:"resumable"`
}

func (m *Manager) orphanParts(cfg config.Config) []OrphanPart {
	known := map[string]Task{}
	canonical := func(path string) string {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return resolved
		}
		return filepath.Clean(path)
	}
	for _, task := range m.queue.list() {
		if task.Resume != nil {
			for _, part := range task.Resume.Files {
				known[canonical(partialPath(part.Dest, part.URL))] = task
			}
		}
		if task.Kind == "move" {
			if dir, ok := findDir(cfg.ModelManager, task.MoveTargetDir); ok {
				root, err := filepath.EvalSymlinks(dir.Path)
				if err == nil {
					for _, rel := range task.MovePartPaths {
						known[canonical(filepath.Join(root, rel))] = task
					}
					for _, rel := range task.MoveInstalledPaths {
						known[canonical(filepath.Join(root, rel))] = task
					}
				}
			}
		}
	}
	var out []OrphanPart
	for _, dir := range cfg.ModelManager.Dirs {
		root, err := filepath.EvalSymlinks(dir.Path)
		if err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".part") {
				return nil
			}
			if task, ok := known[canonical(path)]; ok {
				if task.State == TaskQueued || task.State == TaskRunning || task.State == TaskPaused || task.State == TaskInterrupted {
					return nil
				}
				info, err := entry.Info()
				if err == nil {
					out = append(out, OrphanPart{Path: path, Dir: dir.ID, Size: info.Size(), TaskID: task.ID, Resumable: task.Kind == "download"})
				}
				return nil
			}
			info, err := entry.Info()
			if err == nil {
				out = append(out, OrphanPart{Path: path, Dir: dir.ID, Size: info.Size()})
			}
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

type revisionChangedError struct{ latest string }

func (e revisionChangedError) Error() string {
	return "repository revision changed; choose whether to resume the pinned revision or use the latest revision"
}

func (m *Manager) restoreDownloadTask(ctx context.Context, task Task, dir config.ModelManagerDir, choice string) error {
	resume := task.Resume
	if resume == nil || len(resume.Files) == 0 {
		return errors.New("saved download has no file metadata")
	}
	info, err := m.hf.repoInfo(ctx, resume.Repo)
	if err != nil {
		return err
	}
	if info.SHA != resume.SHA {
		if choice == "" {
			return revisionChangedError{latest: info.SHA}
		}
		if choice == "pinned" { /* keep the saved revision-specific URLs and checksums */
		} else if choice != "latest" {
			return errors.New("invalid revision choice")
		} else {
			var files []string
			if resume.Quant != "" {
				q, ok := findQuant(info, resume.Quant)
				if !ok {
					return errors.New("selected quant is no longer available")
				}
				files = append(files, q.Files...)
			}
			if resume.MMProj != "" {
				p, err := findProjector(info, resume.MMProj)
				if err != nil {
					return err
				}
				files = append(files, p.Files...)
			}
			if len(files) == 0 {
				return errors.New("saved download has no selected files")
			}
			var parts []DownloadPart
			for _, file := range files {
				dest, err := targetPath(dir, resume.Repo, file)
				if err != nil {
					return err
				}
				parts = append(parts, DownloadPart{File: file, Dest: dest, URL: m.hf.fileURL(info.Repo, info.SHA, file), Size: info.Sizes[file], SHA256: info.SHA256[file]})
			}
			resume.SHA, resume.Files = info.SHA, parts
			m.queue.updateID(task.ID, func(saved *Task) { saved.Resume = resume })
		}
	}
	var items []downloadItem
	var reserve int64
	for _, part := range resume.Files {
		dest, pathErr := targetPath(dir, resume.Repo, part.File)
		if pathErr != nil || dest != part.Dest {
			return errOutside
		}
		it := downloadItem{file: part.File, dest: dest, url: part.URL, size: part.Size}
		it.have, err = downloadedBytes(dest, it.url, it.size)
		if err != nil {
			return err
		}
		reserve += max(it.size-it.have, 0)
		items = append(items, it)
	}
	diskID, err := diskIdentity(dir.Path)
	if err != nil {
		return err
	}
	returnIf := m.queue.attachResume(task.ID, diskID, reserve, func(runCtx context.Context, t *Task) (any, error) {
		return m.runDownload(runCtx, t, dir, resume, task.Actor)
	})
	if !returnIf {
		return errors.New("download task changed while preparing resume")
	}
	return nil
}

func totalDownloadSize(items []downloadItem) int64 {
	var total int64
	for _, item := range items {
		total += item.size
	}
	return total
}

func reusableSource(ctx context.Context, mm config.ModelManagerConfig, targetID, repo, file string, size int64, sum string, progress func(int64)) (string, error) {
	if size <= 0 || sum == "" {
		return "", nil
	}
	for _, dir := range mm.Dirs {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if dir.ID == targetID {
			continue
		}
		path, err := targetPath(dir, repo, file)
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != size {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		h := sha256.New()
		var copied int64
		copyErr := func() error {
			buf := make([]byte, 1<<20)
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				n, readErr := f.Read(buf)
				if n > 0 {
					if _, err := h.Write(buf[:n]); err != nil {
						return err
					}
					copied += int64(n)
					if progress != nil {
						progress(copied)
					}
				}
				if readErr == io.EOF {
					return nil
				}
				if readErr != nil {
					return readErr
				}
			}
		}()
		closeErr := f.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr == nil && checkSum(h, sum) == nil {
			return path, nil
		}
	}
	return "", nil
}

// New creates the manager shared by every Server a config reload creates.
// reload must re-read the config file, like SIGHUP does.
func New(configPath, configDir string, reload func()) *Manager {
	m := &Manager{configPath: configPath, configDir: configDir, reload: reload, headers: map[string]*ggufHeader{}, configTaskSem: make(chan struct{}, 1)}
	m.hf = &hfClient{base: "https://huggingface.co", token: m.hfToken, http: &http.Client{Timeout: 0}}
	queuePath := ""
	if configPath != "" {
		queuePath = configPath + ".manager-tasks.json"
	}
	m.queue = newTaskQueueAt(queuePath, func(t Task) {
		m.audit(t.Actor, t.Kind, map[string]any{"task": t.Title, "state": t.State, "error": t.Error, "result": t.Result})
	})
	m.queue.discardParts = func(t Task) { cfg, _ := m.state(); m.discardDownloadParts(cfg, t) }
	return m
}

// Attach points the manager at the server built from cfg.
func (m *Manager) Attach(cfg config.Config, rt Runtime) {
	m.AttachRetiring(cfg, rt, nil)
}
func (m *Manager) Retired() { m.mu.Lock(); defer m.mu.Unlock(); m.retiring = nil }
func (m *Manager) AttachRetiring(cfg config.Config, rt, old Runtime) {
	m.mu.Lock()
	m.generation++
	m.retiring = old
	m.cfg, m.runtime = cfg, rt
	m.mu.Unlock()
	m.cleanupInterruptedMoves(cfg)
}

func (m *Manager) cleanupInterruptedMoves(cfg config.Config) {
	for _, task := range m.queue.list() {
		if task.Kind != "move" || task.State != TaskInterrupted || (len(task.MovePartPaths) == 0 && len(task.MoveInstalledPaths) == 0) {
			continue
		}
		dir, ok := findDir(cfg.ModelManager, task.MoveTargetDir)
		if !ok {
			m.queue.updateID(task.ID, func(t *Task) { t.Error = "interrupted; destination disk is unavailable, copies kept for review" })
			continue
		}
		rootPath, err := filepath.EvalSymlinks(dir.Path)
		if err != nil {
			m.queue.updateID(task.ID, func(t *Task) { t.Error = "interrupted; destination path is unavailable, copies kept for review" })
			continue
		}
		root, err := os.OpenRoot(rootPath)
		if err != nil {
			m.queue.updateID(task.ID, func(t *Task) { t.Error = "interrupted; destination cannot be opened, copies kept for review" })
			continue
		}
		source, sourceErr := resolveMoveSource(cfg.ModelManager, task.MoveSourceDir, task.MovePath, task.MoveSourcePaths)
		if sourceErr != nil || source.unchanged() != nil {
			_ = root.Close()
			m.queue.updateID(task.ID, func(t *Task) { t.Error = "interrupted; source completeness is unknown, destination kept for review" })
			continue
		}
		diskCfg := cfg
		if m.configPath != "" || m.configDir != "" {
			loaded, err := config.LoadConfigSources(m.configPath, m.configDir)
			if err != nil {
				_ = root.Close()
				m.queue.updateID(task.ID, func(t *Task) { t.Error = "interrupted; config cannot be checked, destination kept for review" })
				continue
			}
			diskCfg = loaded
		}
		usedAtDestination := false
		usageUnknown := false
		completeDestination := len(task.MoveInstalledPaths) == len(source.files) && len(task.MoveInstalledPaths) > 0
		for i, rel := range task.MoveInstalledPaths {
			if !filepath.IsLocal(rel) {
				completeDestination = false
				continue
			}
			path := filepath.Join(rootPath, rel)
			fi, err := os.Lstat(path)
			if err != nil || !fi.Mode().IsRegular() || i >= len(source.originals) || fi.Size() != source.originals[i].Size() {
				completeDestination = false
			}
			users, usageErr := modelsUsingFile(cfg, path)
			diskUsers, diskUsageErr := modelsUsingFile(diskCfg, path)
			if usageErr != nil || diskUsageErr != nil {
				usageUnknown = true
			} else if len(users) > 0 || len(diskUsers) > 0 {
				usedAtDestination = true
			}
		}
		if usageUnknown {
			_ = root.Close()
			m.queue.updateID(task.ID, func(t *Task) { t.Error = "interrupted; model usage could not be verified, copies kept for review" })
			continue
		}
		if usedAtDestination {
			_ = root.Close()
			if !completeDestination {
				m.queue.updateID(task.ID, func(t *Task) {
					t.Error = "interrupted; config uses the destination but its files are incomplete, both copies kept for review"
				})
				continue
			}
			m.queue.updateID(task.ID, func(t *Task) {
				t.MovePhase = "removing-source"
				t.MoveFinishAvailable = true
				t.Error = "destination is registered; finish move to remove the source"
			})
			continue
		}
		for _, part := range task.MovePartPaths {
			if filepath.IsLocal(part) {
				_ = root.Remove(part)
			}
		}
		for _, part := range task.MoveInstalledPaths {
			if filepath.IsLocal(part) {
				_ = root.Remove(part)
			}
		}
		_ = root.Close()
		m.queue.updateID(task.ID, func(t *Task) {
			t.Error = "interrupted; partial copies discarded; retry is available"
			t.MovePartPaths = nil
			t.MoveInstalledPaths = nil
			t.MoveFinishAvailable = false
		})
	}
}

func (m *Manager) finishInterruptedMove(id, actor string) error {
	task, ok := m.queue.get(id)
	if !ok || task.Kind != "move" || (task.State != TaskInterrupted && task.State != TaskFailed) || !task.MoveFinishAvailable {
		return errors.New("move is not ready to finish")
	}
	cfg, _ := m.state()
	source, err := resolveMoveSource(cfg.ModelManager, task.MoveSourceDir, task.MovePath, task.MoveSourcePaths)
	if err != nil || source.unchanged() != nil {
		return errors.New("move source changed; both copies kept")
	}
	if len(task.MoveInstalledPaths) != len(source.files) {
		return errors.New("move destination is incomplete; both copies kept")
	}
	target, ok := findDir(cfg.ModelManager, task.MoveTargetDir)
	if !ok {
		return errors.New("move destination is no longer configured")
	}
	root, err := filepath.EvalSymlinks(target.Path)
	if err != nil {
		return errors.New("move destination is unavailable")
	}
	destinationUsed := false
	for i, rel := range task.MoveInstalledPaths {
		if !filepath.IsLocal(rel) {
			return errOutside
		}
		path := filepath.Join(root, rel)
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() || i >= len(source.originals) || fi.Size() != source.originals[i].Size() {
			return fmt.Errorf("destination file is incomplete: %s", filepath.Base(path))
		}
		users, usageErr := modelsUsingFile(cfg, path)
		if usageErr != nil {
			return usageErr
		}
		if len(users) > 0 {
			destinationUsed = true
		}
	}
	if !destinationUsed {
		return errors.New("no configured model uses the move destination")
	}
	if m.configPath != "" || m.configDir != "" {
		diskCfg, err := config.LoadConfigSources(m.configPath, m.configDir)
		if err != nil {
			return errors.New("config cannot be checked; source kept")
		}
		used := false
		for _, rel := range task.MoveInstalledPaths {
			users, err := modelsUsingFile(diskCfg, filepath.Join(root, rel))
			if err != nil {
				return err
			}
			used = used || len(users) > 0
		}
		if !used {
			return errors.New("on-disk config no longer uses the move destination")
		}
	}
	run := func(ctx context.Context, t *Task) (any, error) {
		if err := m.queue.acquireDisk(ctx, t); err != nil {
			return nil, err
		}
		if err := source.unchanged(); err != nil {
			return nil, err
		}
		if err := m.verifyMoveDestination(task); err != nil {
			return nil, err
		}
		if err := m.queue.commit(ctx, t); err != nil {
			return nil, err
		}
		if err := m.removeUnused(ctx, source); err != nil {
			return nil, err
		}
		return map[string]any{"path": filepath.Join(root, task.MoveInstalledPaths[0]), "finished": true}, nil
	}
	if !m.queue.retryMove(id, run) {
		return errors.New("move changed while finishing")
	}
	m.audit(actor, "move-finish-queued", map[string]any{"task": id, "path": task.MovePath})
	return nil
}

func (m *Manager) verifyMoveDestination(task Task) error {
	cfg, _ := m.state()
	source, err := resolveMoveSource(cfg.ModelManager, task.MoveSourceDir, task.MovePath, task.MoveSourcePaths)
	if err != nil || source.unchanged() != nil || len(task.MoveInstalledPaths) != len(source.files) {
		return errors.New("move source or destination is incomplete; both copies kept")
	}
	target, ok := findDir(cfg.ModelManager, task.MoveTargetDir)
	if !ok {
		return errors.New("move destination is no longer configured")
	}
	root, err := filepath.EvalSymlinks(target.Path)
	if err != nil {
		return errors.New("move destination is unavailable")
	}
	used := false
	for i, rel := range task.MoveInstalledPaths {
		if !filepath.IsLocal(rel) {
			return errOutside
		}
		path := filepath.Join(root, rel)
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() || i >= len(source.originals) || fi.Size() != source.originals[i].Size() {
			return fmt.Errorf("destination file is incomplete: %s", filepath.Base(path))
		}
		users, usageErr := modelsUsingFile(cfg, path)
		if usageErr != nil {
			return usageErr
		}
		used = used || len(users) > 0
	}
	if m.configPath != "" || m.configDir != "" {
		diskCfg, err := config.LoadConfigSources(m.configPath, m.configDir)
		if err != nil {
			return errors.New("config cannot be checked; source kept")
		}
		diskUsed := false
		for _, rel := range task.MoveInstalledPaths {
			users, usageErr := modelsUsingFile(diskCfg, filepath.Join(root, rel))
			if usageErr != nil {
				return usageErr
			}
			diskUsed = diskUsed || len(users) > 0
		}
		used = used && diskUsed
	}
	if !used {
		return errors.New("no configured model uses the complete move destination")
	}
	return nil
}

func (m *Manager) state() (config.Config, Runtime) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg, m.runtime
}

func (m *Manager) hfToken() string {
	cfg, _ := m.state()
	if cfg.ModelManager.HFTokenFile == "" {
		return ""
	}
	b, err := os.ReadFile(cfg.ModelManager.HFTokenFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Logger is the llama-swap log the manager's actions also go to, so they
// show on the Logs page and not only in the audit file.
type Logger interface {
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
}

// SetLogger is called once at start, before the manager serves requests.
func (m *Manager) SetLogger(l Logger) { m.log = l }

func (m *Manager) audit(actor, action string, detail map[string]any) {
	if m.log != nil {
		// The Logs page needs no manager key: the full command stays in the audit file.
		shown := maps.Clone(detail)
		delete(shown, "cmd")
		d, _ := json.Marshal(shown)
		if e, _ := detail["error"].(string); e != "" || detail["state"] == "failed" {
			m.log.Warnf("model manager: %s by %s: %s", action, actor, d)
		} else {
			m.log.Infof("model manager: %s by %s: %s", action, actor, d)
		}
	}
	cfg, _ := m.state()
	if cfg.ModelManager.AuditLog == "" {
		return
	}
	line, _ := json.Marshal(map[string]any{"time": time.Now().Format(time.RFC3339), "actor": actor, "action": action, "detail": detail})
	m.auditMu.Lock()
	defer m.auditMu.Unlock()
	f, err := os.OpenFile(cfg.ModelManager.AuditLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.Write(append(line, '\n'))
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil && m.log != nil {
		m.log.Warnf("model manager: cannot append audit log: %v", err)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		writeJSON(w, status, map[string]string{"error": err.Error(), "code": coded.ErrorCode()})
		return
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// crossSite reports a browser request started by another origin. Non-browser
// clients send neither header and are judged by the key alone.
func crossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return true
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return true
		}
	}
	return false
}

// authorize returns the actor alias ("key-N") for a valid X-Manager-Key.
func authorize(cfg config.ModelManagerConfig, r *http.Request) (string, bool) {
	got := []byte(r.Header.Get("X-Manager-Key"))
	actor := ""
	for i, k := range cfg.APIKeys {
		if strings.TrimSpace(k) != "" && subtle.ConstantTimeCompare(got, []byte(k)) == 1 && actor == "" {
			actor = "key-" + strconv.Itoa(i+1)
		}
	}
	return actor, actor != ""
}

func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg, _ := m.state()
	mm := cfg.ModelManager
	if !mm.Active() {
		writeErr(w, http.StatusForbidden, errors.New("model manager disabled: set modelManager.enabled and modelManager.apiKeys"))
		return
	}
	if crossSite(r) {
		writeErr(w, http.StatusForbidden, errors.New("cross-site request refused"))
		return
	}
	actor, ok, limited := m.authenticate(mm, r)
	if limited {
		w.Header().Set("Retry-After", "60")
		writeErr(w, 429, errors.New("too many failed sign-in attempts"))
		return
	}
	if !ok {
		writeErr(w, http.StatusUnauthorized, errors.New("missing or invalid X-Manager-Key"))
		return
	}
	if r.Method == http.MethodPost && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, errors.New("content-type must be application/json"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)

	path := strings.TrimPrefix(r.URL.Path, "/api/manager")
	switch {
	case r.Method == http.MethodGet && path == "/status":
		m.handleStatus(w, cfg)
	case r.Method == http.MethodGet && path == "/search":
		res, err := m.hf.search(r.Context(), r.URL.Query().Get("q"), r.URL.Query().Get("sort"))
		reply(w, res, err)
	case r.Method == http.MethodGet && path == "/repo":
		res, err := m.hf.repoInfo(r.Context(), r.URL.Query().Get("repo"))
		reply(w, res, err)
	case r.Method == http.MethodGet && path == "/estimate":
		m.handleEstimate(w, r, mm)
	case r.Method == http.MethodGet && path == "/local":
		writeJSON(w, http.StatusOK, scanLocal(cfg))
	case r.Method == http.MethodGet && path == "/edit", r.Method == http.MethodPost && (path == "/edit/preview" || path == "/edit/apply" || path == "/edit/context"):
		m.handleEdit(w, r, actor, cfg, path)
	case r.Method == http.MethodPost && (path == "/merge/preview" || path == "/merge/apply"):
		m.handleMerge(w, r, actor, path)
	case r.Method == http.MethodGet && path == "/merge/suggestions":
		m.handleMergeSuggestions(w, cfg)
	case r.Method == http.MethodGet && path == "/routing":
		m.handleRoutingGet(w, cfg, r.URL.Query().Get("suggest") == "gpu")
	case r.Method == http.MethodPost && path == "/routing":
		m.handleRoutingPost(w, r, actor)
	case r.Method == http.MethodGet && path == "/settings":
		m.handleSettingsGet(w, cfg)
	case r.Method == http.MethodPost && path == "/settings":
		m.handleSettingsPost(w, r, actor)
	case r.Method == http.MethodPost && path == "/unload-models":
		m.handleUnloadModels(w, r)
	case r.Method == http.MethodGet && path == "/tasks":
		writeJSON(w, http.StatusOK, m.queue.list())
	case r.Method == http.MethodGet && path == "/orphans":
		writeJSON(w, http.StatusOK, m.orphanParts(cfg))
	case r.Method == http.MethodGet && path == "/storage":
		configs, err := m.storageConfigs()
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("cannot verify active model paths: %w", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"devices": m.storageInventory(r.Context(), combinedStorageConfig(configs))})
	case r.Method == http.MethodGet && path == "/storage/leftovers":
		configs, err := m.storageConfigs()
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("cannot verify active model paths: %w", err))
			return
		}
		snapshot := m.storageSnapshotForConfigs(r.Context(), configs)
		writeJSON(w, http.StatusOK, map[string]any{"items": snapshot.items})
	case r.Method == http.MethodPost && path == "/storage/duplicates":
		m.handleStorageDuplicateScan(w, r, actor)
	case r.Method == http.MethodPost && path == "/storage/delete":
		m.handleStorageDelete(w, r, actor)
	case r.Method == http.MethodPost && path == "/orphans/delete":
		var req struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, 400, err)
			return
		}
		if err := m.deleteOrphan(cfg, req.Path); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/tasks/") && strings.HasSuffix(path, "/cancel"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/tasks/"), "/cancel")
		var cancelRequest struct {
			Discard bool `json:"discard"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&cancelRequest)
		}
		task, _ := m.queue.get(id)
		if !m.queue.cancelWithOption(id, cancelRequest.Discard) {
			writeErr(w, http.StatusNotFound, errors.New("no cancellable task with that id"))
			return
		}
		if cancelRequest.Discard && task.State == TaskQueued {
			m.discardDownloadParts(cfg, task)
		}
		m.audit(actor, "cancel", map[string]any{"task": id})
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/tasks/") && strings.HasSuffix(path, "/finish-move"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/tasks/"), "/finish-move")
		if err := m.finishInterruptedMove(id, actor); err != nil {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued"})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/tasks/") && strings.HasSuffix(path, "/pause"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/tasks/"), "/pause")
		if !m.queue.pause(id) {
			writeErr(w, http.StatusConflict, errors.New("task cannot be paused"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/tasks/") && strings.HasSuffix(path, "/resume"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/tasks/"), "/resume")
		var resumeRequest struct {
			Revision string `json:"revision"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&resumeRequest)
		}
		task, ok := m.queue.get(id)
		if !ok || task.Resume == nil {
			writeErr(w, http.StatusConflict, errors.New("task has no resumable download metadata"))
			return
		}
		cfg, _ := m.state()
		dir, found := findDir(cfg.ModelManager, task.Resume.Dir)
		if !found {
			writeErr(w, http.StatusConflict, errors.New("download destination is no longer configured"))
			return
		}
		free, total, spaceErr := diskSpace(dir.Path)
		if spaceErr != nil {
			writeErr(w, http.StatusInternalServerError, spaceErr)
			return
		}
		margin := int64(float64(total) * cfg.ModelManager.FreeMarginPercent / 100)
		if err := m.restoreDownloadTask(r.Context(), task, dir, resumeRequest.Revision); err != nil {
			var changed revisionChangedError
			if errors.As(err, &changed) {
				writeJSON(w, http.StatusConflict, map[string]string{"code": "repo_revision_changed", "message": err.Error(), "latestSHA": changed.latest})
			} else {
				writeErr(w, http.StatusConflict, err)
			}
			return
		}
		task, _ = m.queue.get(id)
		if !m.queue.canResumeDisk(id, free, margin) {
			writeErr(w, http.StatusInsufficientStorage, errDiskSpace)
			return
		}
		if !m.queue.resume(id) {
			writeErr(w, http.StatusConflict, errors.New("task cannot be resumed in this server session"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/tasks/") && strings.HasSuffix(path, "/retry"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/tasks/"), "/retry")
		task, ok := m.queue.get(id)
		if !ok || task.Kind != "move" || task.State != TaskInterrupted || task.MoveSourceDir == "" || task.MoveTargetDir == "" {
			writeErr(w, http.StatusConflict, errors.New("move task is not retryable"))
			return
		}
		var paths []string
		if dir, found := findDir(mm, task.MoveSourceDir); found {
			if dir.Kind == "assets" {
				if root, err := filepath.EvalSymlinks(dir.Path); err == nil {
					for _, rel := range task.MoveSourcePaths {
						paths = append(paths, filepath.Join(root, rel))
					}
				}
			}
		}
		body, _ := json.Marshal(localRequest{Dir: task.MoveSourceDir, Path: task.MovePath, To: task.MoveTargetDir, Paths: paths})
		retry := r.Clone(r.Context())
		retry.Body = io.NopCloser(bytes.NewReader(body))
		m.handleMove(w, retry, actor)
	case r.Method == http.MethodPost && path == "/download":
		m.handleDownload(w, r, actor, mm)
	case r.Method == http.MethodPost && path == "/local/delete":
		m.handleDelete(w, r, actor)
	case r.Method == http.MethodPost && path == "/local/move":
		m.handleMove(w, r, actor)
	case r.Method == http.MethodPost && (path == "/register/preview" || path == "/register/apply" || path == "/register/context"):
		m.handleRegister(w, r, actor, path == "/register/apply")
	case r.Method == http.MethodPost && path == "/register/inspect":
		m.handleRegisterInspect(w, r, cfg)
	default:
		writeErr(w, http.StatusNotFound, errors.New("not found"))
	}
}

func (m *Manager) deleteOrphan(cfg config.Config, path string) error {
	var found *OrphanPart
	for _, part := range m.orphanParts(cfg) {
		if part.Path == path {
			copy := part
			found = &copy
			break
		}
	}
	if found == nil {
		return errors.New("partial file is no longer an orphan")
	}
	m.queue.mu.Lock()
	defer m.queue.mu.Unlock()
	for _, task := range m.queue.tasks {
		if taskUsesPath(cfg, *task, path) {
			return errors.New("partial file belongs to a task that is still active")
		}
	}
	dir, ok := findDir(cfg.ModelManager, found.Dir)
	if !ok {
		return errOutside
	}
	rootPath, err := filepath.EvalSymlinks(dir.Path)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	rel, err := filepath.Rel(rootPath, found.Path)
	if err != nil || !filepath.IsLocal(rel) {
		return errOutside
	}
	return root.Remove(rel)
}

func taskUsesPath(cfg config.Config, task Task, path string) bool {
	if task.State != TaskQueued && task.State != TaskRunning && task.State != TaskPaused && task.State != TaskInterrupted {
		return false
	}
	clean := func(p string) string {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return resolved
		}
		return filepath.Clean(p)
	}
	path = clean(path)
	if task.Resume != nil {
		for _, part := range task.Resume.Files {
			if clean(partialPath(part.Dest, part.URL)) == path {
				return true
			}
		}
	}
	if task.Kind == "move" {
		if dir, ok := findDir(cfg.ModelManager, task.MoveTargetDir); ok {
			if root, err := filepath.EvalSymlinks(dir.Path); err == nil {
				for _, rel := range append(slices.Clone(task.MovePartPaths), task.MoveInstalledPaths...) {
					if clean(filepath.Join(root, rel)) == path {
						return true
					}
				}
			}
		}
	}
	return false
}

func (m *Manager) discardDownloadParts(cfg config.Config, task Task) {
	if task.Resume == nil {
		return
	}
	dir, ok := findDir(cfg.ModelManager, task.Resume.Dir)
	if !ok {
		return
	}
	rootPath, err := filepath.EvalSymlinks(dir.Path)
	if err != nil {
		return
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return
	}
	defer root.Close()
	for _, part := range task.Resume.Files {
		want, err := targetPath(dir, task.Resume.Repo, part.File)
		if err != nil || want != part.Dest {
			continue
		}
		partial := partialPath(part.Dest, part.URL)
		rel, err := filepath.Rel(rootPath, partial)
		if err == nil && filepath.IsLocal(rel) {
			_ = root.Remove(rel)
		}
	}
}

func (m *Manager) handleUnloadModels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Models []string `json:"models"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid model list"))
		return
	}
	m.mu.RLock()
	rt := m.runtime
	m.mu.RUnlock()
	u, ok := rt.(idleUnloader)
	if !ok {
		writeErr(w, http.StatusNotImplemented, errors.New("the active server cannot unload models through Model Manager"))
		return
	}
	if len(req.Models) == 0 {
		writeErr(w, http.StatusConflict, errors.New("no loaded models to unload"))
		return
	}
	if err := u.UnloadModelsWhenIdle(req.Models); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "unloaded"})
}

func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (m *Manager) handleStatus(w http.ResponseWriter, cfg config.Config) {
	mm := cfg.ModelManager
	type tpl struct {
		Name       string   `json:"name"`
		Group      string   `json:"group"`
		DefaultCtx int      `json:"defaultCtx"`
		MaxCtx     int      `json:"maxCtx"`
		KVTypes    []string `json:"kvTypes"`
	}
	var tpls []tpl
	for name, t := range mm.Templates {
		tpls = append(tpls, tpl{name, t.Group, t.DefaultCtx, t.MaxCtx, t.KVTypes})
	}
	slices.SortFunc(tpls, func(a, b tpl) int { return strings.Compare(a.Name, b.Name) })
	m.mu.RLock()
	rt, old := m.runtime, m.retiring
	m.mu.RUnlock()
	var running []string
	if rt != nil {
		running = slices.Clone(rt.RunningModels())

		if old != nil {
			running = append(running, old.RunningModels()...)
		}
	}
	vram, ram, vramSrc, ramSrc := m.limits(mm)
	detectedHW := m.detected()
	var capacityPools map[string]int64
	if cfg.Routing.Router.Settings.Capacity != nil {
		capacityPools = cfg.Routing.Router.Settings.Capacity.Pools
	}
	poolAssignments := map[string]string{}
	for _, gpu := range detectedHW.GPUs {
		if pool := inferPoolForGPU(cfg, gpu.UUID); pool != "" {
			poolAssignments[gpu.UUID] = pool
		}
	}
	registered := slices.Sorted(maps.Keys(cfg.Models))
	selectors := make([]map[string]any, 0, len(cfg.Selectors))
	for id, selector := range cfg.Selectors {
		selectors = append(selectors, map[string]any{"id": id, "targets": selector.Targets})
	}
	slices.SortFunc(selectors, func(a, b map[string]any) int { return strings.Compare(a["id"].(string), b["id"].(string)) })
	writeJSON(w, http.StatusOK, map[string]any{
		"registered": registered,
		"dirs":       dirInfos(mm), "templates": tpls, "allowedFlags": mm.AllowedFlags,
		"vramGiB": vram, "ramGiB": ram, "vramSource": vramSrc, "ramSource": ramSrc, "running": running, "busy": m.queue.busy(),
		"hfToken": m.hfToken() != "", "freeMarginPercent": mm.FreeMarginPercent,
		"gpus": detectedHW.GPUs, "selectors": selectors,
		"capacityPools":      capacityPools,
		"gpuPoolAssignments": poolAssignments,
		"placementActive":    cfg.Routing.Router.Use == "capacity" && cfg.Routing.Router.Settings.Capacity != nil && cfg.Routing.Router.Settings.Capacity.Placement != nil,
		"routerUse":          cfg.Routing.Router.Use,
	})
}

func (m *Manager) header(ctx context.Context, repo, sha, file string, size int64) (*ggufHeader, error) {
	key := repo + "@" + sha + "/" + file
	m.cacheMu.Lock()
	h := m.headers[key]
	m.cacheMu.Unlock()
	if h != nil {
		return h, nil
	}
	h, err := m.hf.remoteHeader(ctx, repo, sha, file, size)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	m.cacheMu.Lock()
	if len(m.headers) >= 16 {
		m.headers = map[string]*ggufHeader{}
	}
	m.headers[key] = h
	m.cacheMu.Unlock()
	return h, nil
}

// findQuant finds a quant by name, or by one of its files: a split set and a
// single file can share a name.
func findQuant(info *RepoInfo, name string) (Quant, bool) {
	for _, q := range info.Quants {
		if q.Name == name || slices.Contains(q.Files, name) {
			return q, true
		}
	}
	return Quant{}, false
}

func (m *Manager) handleEstimate(w http.ResponseWriter, r *http.Request, mm config.ModelManagerConfig) {
	q := r.URL.Query()
	ctxLen, _ := strconv.Atoi(q.Get("ctx"))
	if ctxLen <= 0 {
		ctxLen = 16384
	}
	kv := q.Get("kv")
	if kv == "" {
		kv = "q8_0"
	}
	info, err := m.hf.repoInfo(r.Context(), q.Get("repo"))
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if !sameRevision(w, info, q.Get("sha")) {
		return
	}
	quant, ok := findQuant(info, q.Get("quant"))
	if !ok || quant.MMProj {
		writeErr(w, http.StatusBadRequest, errors.New("unknown quant"))
		return
	}
	proj, err := findProjector(info, q.Get("mmproj"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var parts []*ggufHeader
	for _, f := range quant.Files {
		h, err := m.header(r.Context(), info.Repo, info.SHA, f, info.Sizes[f])
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		parts = append(parts, h)
	}
	tpl, ok := mm.Templates[q.Get("template")]
	if !ok {
		writeErr(w, http.StatusBadRequest, errors.New("unknown template"))
		return
	}
	vram, ram, _, _ := m.limits(mm)
	reserve, err := strconv.Atoi(q.Get("reserve"))
	if err != nil && q.Get("reserve") != "" {
		writeErr(w, http.StatusBadRequest, errors.New("invalid VRAM reserve"))
		return
	}
	e, _, err := m.proposePlacement(parts, proj.Size, ctxLen, kv, vram, ram, tpl.Cmd, q.Get("policy"), reserve)
	reply(w, e, err)
}

// findProjector returns the projector named name; an empty name selects none.
func findProjector(info *RepoInfo, name string) (Quant, error) {
	if name == "" {
		return Quant{}, nil
	}
	if p, ok := findQuant(info, name); ok && p.MMProj {
		return p, nil
	}
	return Quant{}, fmt.Errorf("unknown projector %q", name)
}

// sameRevision rejects a selection made from an older file list: the same
// quant name can stand for other files in a newer revision.
func sameRevision(w http.ResponseWriter, info *RepoInfo, sha string) bool {
	if sha != "" && sha != info.SHA {
		writeErr(w, http.StatusConflict, errors.New("the repository changed since its files were listed; refresh it"))
		return false
	}
	return true
}

type downloadRequest struct {
	Repo   string `json:"repo"`
	SHA    string `json:"sha"`
	Quant  string `json:"quant"`
	MMProj string `json:"mmproj"`
	Dir    string `json:"dir"`
}

func (m *Manager) handleDownload(w http.ResponseWriter, r *http.Request, actor string, mm config.ModelManagerConfig) {
	var req downloadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	dir, ok := findDir(mm, req.Dir)
	if !ok {
		writeErr(w, http.StatusBadRequest, errors.New("unknown dir"))
		return
	}
	info, err := m.hf.repoInfo(r.Context(), req.Repo)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if !sameRevision(w, info, req.SHA) {
		return
	}
	var files []string
	for _, name := range []string{req.Quant, req.MMProj} {
		if name == "" {
			continue
		}
		q, ok := findQuant(info, name)
		if name == req.MMProj {
			q, err = findProjector(info, name)
			ok = err == nil
		}
		if !ok {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("unknown quant %q", name))
			return
		}
		files = append(files, q.Files...)
	}
	if len(files) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("nothing to download"))
		return
	}

	var items []downloadItem
	var need, total int64
	for _, f := range files {
		dest, err := targetPath(dir, info.Repo, f)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		it := downloadItem{file: f, dest: dest, url: m.hf.fileURL(info.Repo, info.SHA, f), size: info.Sizes[f]}
		it.have, err = downloadedBytes(dest, it.url, it.size)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		need += max(it.size-it.have, 0)
		total += it.size
		items = append(items, it)
	}
	free, size, err := diskSpace(dir.Path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	margin := int64(float64(size) * mm.FreeMarginPercent / 100)
	if free-need < margin {
		msg := fmt.Sprintf("not enough space in %s: need %.2f GiB, %.2f GiB free", dir.Label, float64(need)/gib, float64(free)/gib)
		if margin > 0 {
			msg += fmt.Sprintf(", %.0f%% (%.2f GiB) must stay free", mm.FreeMarginPercent, float64(margin)/gib)
		}
		m.audit(actor, "download-refused", map[string]any{"repo": info.Repo, "quant": req.Quant, "dir": dir.ID, "error": msg})
		writeErr(w, http.StatusInsufficientStorage, errors.New(msg))
		return
	}

	title := fmt.Sprintf("%s · %s → %s", info.Repo, req.Quant, dir.ID)
	diskID, err := diskIdentity(dir.Path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	resumeData := &DownloadResume{Repo: req.Repo, SHA: info.SHA, Quant: req.Quant, MMProj: req.MMProj, Dir: req.Dir, Files: downloadResumeParts(items, info.SHA256)}
	t, err := m.queue.addDisk("", diskID, free, margin, need, "download", title, actor, func(ctx context.Context, t *Task) (any, error) {
		m.queue.update(t, func(t *Task) { t.Resume = resumeData })
		return m.runDownload(ctx, t, dir, resumeData, actor)
	})
	if err != nil {
		writeQueueErr(w, t, err)
		return
	}
	m.queue.updateID(t.ID, func(task *Task) {
		task.Resume = &DownloadResume{Repo: req.Repo, SHA: info.SHA, Quant: req.Quant, MMProj: req.MMProj, Dir: req.Dir, Files: downloadResumeParts(items, info.SHA256)}
	})
	m.audit(actor, "download-queued", map[string]any{"repo": info.Repo, "sha": info.SHA, "quant": req.Quant, "mmproj": req.MMProj, "dir": dir.ID})
	writeJSON(w, http.StatusAccepted, t)
}

type downloadItem struct {
	file, dest, url, source string
	size, have              int64
}

func downloadResumeParts(items []downloadItem, sums map[string]string) []DownloadPart {
	parts := make([]DownloadPart, len(items))
	for i, item := range items {
		parts[i] = DownloadPart{File: item.file, Dest: item.dest, URL: item.url, Size: item.size, SHA256: sums[item.file]}
	}
	return parts
}

func (m *Manager) runDownload(ctx context.Context, task *Task, dir config.ModelManagerDir, resume *DownloadResume, actor string) (any, error) {
	current, _ := m.state()
	disk, ok := findDir(current.ModelManager, dir.ID)
	if !ok || disk.Path != dir.Path {
		return nil, errors.New("destination changed")
	}
	root, err := filepath.EvalSymlinks(disk.Path)
	if err != nil {
		return nil, err
	}
	limitMBps := current.ModelManager.DownloadLimitMBps
	items := make([]downloadItem, 0, len(resume.Files))
	var remaining, total int64
	for _, part := range resume.Files {
		dest, err := targetPath(disk, resume.Repo, part.File)
		if err != nil || dest != part.Dest {
			return nil, errOutside
		}
		it := downloadItem{file: part.File, dest: dest, url: part.URL, size: part.Size}
		it.have, err = downloadedBytes(dest, it.url, it.size)
		if err != nil {
			return nil, err
		}
		if it.have == 0 {
			m.queue.update(task, func(t *Task) { t.Message = "Checking existing copy: " + filepath.Base(part.File) })
			source, err := reusableSource(ctx, current.ModelManager, dir.ID, resume.Repo, part.File, it.size, part.SHA256, func(n int64) {
				m.queue.update(task, func(t *Task) {
					t.Message = fmt.Sprintf("Checking existing copy: %s (%d bytes scanned)", filepath.Base(part.File), n)
				})
			})
			if err != nil {
				return nil, err
			}
			it.source = source
		}
		if it.source != "" {
			remaining += it.size
		} else {
			remaining += max(it.size-it.have, 0)
		}
		total += it.size
		items = append(items, it)
	}
	if err := checkSpace(disk.Path, remaining, current.ModelManager.FreeMarginPercent); err != nil {
		return nil, err
	}
	m.queue.update(task, func(t *Task) { t.BytesTotal = total })
	var base int64
	var warnings []string
	retryBudget := &downloadRetryBudget{highest: -1}
	var reusedInstalled []string
	keepReused := false
	defer func() {
		if !keepReused {
			if dstRoot, err := os.OpenRoot(root); err == nil {
				for _, rel := range reusedInstalled {
					_ = dstRoot.Remove(rel)
				}
				_ = dstRoot.Close()
			}
		}
	}()
	start, last, lastBytes := time.Now(), time.Now(), int64(0)
	for i, it := range items {
		m.queue.update(task, func(t *Task) { t.Message = filepath.Base(it.dest) })
		var commit func() error
		if i == len(items)-1 {
			commit = func() error { return m.queue.commit(ctx, task) }
		}
		if it.source != "" {
			rel, err := filepath.Rel(root, it.dest)
			if err != nil || !filepath.IsLocal(rel) {
				return nil, errOutside
			}
			dstRoot, err := os.OpenRoot(root)
			if err != nil {
				return nil, err
			}
			err = copyFile(ctx, dstRoot, it.source, rel, func(n int64) {
				m.queue.update(task, func(t *Task) {
					t.BytesDone = base + n
					t.ReservedBytes = max(it.size-n, 0)
					for _, later := range items[i+1:] {
						t.ReservedBytes += max(later.size-later.have, 0)
					}
				})
			})
			if err != nil {
				dstRoot.Close()
				return nil, err
			}
			f, err := dstRoot.Open(rel)
			if err != nil {
				dstRoot.Close()
				return nil, err
			}
			h := sha256.New()
			_, err = io.Copy(h, f)
			_ = f.Close()
			if err != nil || checkSum(h, resume.Files[i].SHA256) != nil {
				_ = dstRoot.Remove(rel)
				dstRoot.Close()
				return nil, errors.New("reused file failed checksum verification")
			}
			fi, err := dstRoot.Lstat(rel)
			if err != nil {
				dstRoot.Close()
				return nil, err
			}
			reusedInstalled = append(reusedInstalled, rel)
			if i == len(items)-1 {
				if err := m.queue.commit(ctx, task); err != nil {
					if cur, e := dstRoot.Lstat(rel); e == nil && os.SameFile(cur, fi) {
						_ = dstRoot.Remove(rel)
					}
					dstRoot.Close()
					return nil, err
				}
			}
			_ = dstRoot.Close()
			base += it.size
			continue
		}
		var largest int64
		err := downloadWithRetryBudget(ctx, m.hf, it.url, root, it.dest, it.size, resume.Files[i].SHA256, limitMBps, func(n int64) {
			now := time.Now()
			m.queue.update(task, func(t *Task) {
				if n == 0 && largest > 0 {
					t.Warning = "Server does not support Range; restarting this file from zero"
				}
				if n > largest {
					largest = n
				}
				t.BytesDone = base + n
				t.ReservedBytes = max(it.size-n, 0)
				for _, later := range items[i+1:] {
					t.ReservedBytes += max(later.size-later.have, 0)
				}
				if dt := now.Sub(last).Seconds(); dt >= 1 {
					t.Speed = float64(t.BytesDone-lastBytes) / dt
					last, lastBytes = now, t.BytesDone
				}
			})
		}, commit, retryBudget, base)
		if err != nil {
			var warning installedWarning
			if !errors.As(err, &warning) {
				return nil, err
			}
			warnings = append(warnings, warning.Error())
		}
		base += it.size
	}
	keepReused = true
	if len(warnings) > 0 {
		m.queue.update(task, func(t *Task) { t.Warning = strings.Join(warnings, "; ") })
	}
	return map[string]any{"files": len(items), "seconds": int(time.Since(start).Seconds()), "path": filepath.Dir(items[0].dest)}, nil
}

// idle reports why the GPU host is not idle, or "" when it is.
func (m *Manager) idle() string {
	m.mu.RLock()
	rt, retiring := m.runtime, m.retiring != nil
	m.mu.RUnlock()
	if retiring {
		return "previous server still shutting down"
	}
	if rt == nil {
		return "server not ready"
	}
	if running := rt.RunningModels(); len(running) > 0 {
		return "models are loaded: " + strings.Join(running, ", ")
	}
	if n := rt.InflightCount(); n > 0 {
		return fmt.Sprintf("%d requests in flight", n)
	}
	return ""
}

func (m *Manager) handleRegister(w http.ResponseWriter, r *http.Request, actor string, apply bool) {
	var req RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if m.configPath == "" {
		writeErr(w, http.StatusConflict, errors.New("registration needs -config"))
		return
	}
	if m.configDir != "" {
		if rel, err := filepath.Rel(m.configDir, m.configPath); err == nil && !strings.HasPrefix(rel, "..") {
			writeErr(w, http.StatusConflict, errors.New("registration does not support a -config inside -config-dir"))
			return
		}
	}
	m.applyMu.Lock()
	defer m.applyMu.Unlock()

	cfg, _ := m.state()
	realPath, err := filepath.EvalSymlinks(m.configPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	raw, err := os.ReadFile(realPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	p, err := m.plan(cfg, raw, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	candidate, err := m.loadCandidate(realPath, p.newRaw)
	if err == nil && !registerPlanPresent(candidate, candidate, p, req) {
		err = errors.New("new model or selector missing after validation")
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !apply {
		writeJSON(w, http.StatusOK, p)
		return
	}
	if req.ConfigSHA != p.ConfigSHA {
		writeErr(w, http.StatusConflict, errors.New("config changed since the preview: preview again"))
		return
	}
	if req.PlanSHA != p.PlanSHA {
		writeErr(w, http.StatusConflict, errors.New("the registration changed since the preview: preview again"))
		return
	}
	if why := m.idle(); why != "" {
		writeErr(w, http.StatusConflict, fmt.Errorf("reload deferred, %s; retry when idle", why))
		return
	}
	generation := m.version()
	backup, err := backupConfig(realPath, raw)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := writeFileAtomic(realPath, p.newRaw, m.sameConfig(realPath, raw)); err != nil {
		os.Remove(backup)
		if errors.Is(err, errConfigChanged) {
			writeErr(w, http.StatusConflict, fmt.Errorf("%w, preview again", err))
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	m.audit(actor, "register", map[string]any{"model": p.Name, "group": p.Group, "cmd": p.Cmd, "backup": backup})
	if err := m.awaitReload(generation, func(c config.Config) bool {
		return registerPlanPresent(c, candidate, p, req) && reflect.DeepEqual(c.Routing, candidate.Routing)
	}); err != nil {
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{"backup": backup, "saved": true,
			"error": fmt.Sprintf("config saved (backup: %s), but the reload was not confirmed: %v", backup, err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plan": p, "backup": backup})
}

// loadCandidate loads raw as if it replaced the config file at realPath.
func (m *Manager) loadCandidate(realPath string, raw []byte) (config.Config, error) {
	tmp, err := os.CreateTemp(filepath.Dir(realPath), ".manager-candidate-*.tmp")
	if err != nil {
		return config.Config{}, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return config.Config{}, err
	}
	tmp.Close()
	cfg, err := config.LoadConfigSources(tmp.Name(), m.configDir)
	if err != nil {
		return config.Config{}, fmt.Errorf("new config does not validate: %w", err)
	}
	return cfg, nil
}

// sameConfig checks that -config still resolves to realPath and that the
// file still holds raw. Hand edits take no lock, so this is checked last,
// right before the replace; a write between the two cannot be detected.
func (m *Manager) sameConfig(realPath string, raw []byte) func() error {
	return func() error {
		if now, err := filepath.EvalSymlinks(m.configPath); err != nil || now != realPath {
			return errConfigChanged
		}
		if now, err := os.ReadFile(realPath); err != nil || !bytes.Equal(now, raw) {
			return errConfigChanged
		}
		return nil
	}
}

var errConfigChanged = errors.New("the config changed while saving; nothing saved")

// writeFileAtomic replaces path with data; check, when set, runs just before.
func writeFileAtomic(path string, data []byte, check func() error) error {
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".manager-write-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	tmp.Close()
	if err := os.Chmod(name, mode); err != nil {
		os.Remove(name)
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			os.Remove(name)
			return err
		}
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

type authWindow struct {
	until time.Time
	count int
}

func remoteHost(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// strongKeyMin is the key length that cannot be guessed within the throttle.
const strongKeyMin = 24

// strongKeyOnly answers a throttled peer: behind a reverse proxy all clients
// share one address, so refusing every key would let anyone lock the operator
// out. A long key is still accepted; anything else stays throttled.
func strongKeyOnly(mm config.ModelManagerConfig, r *http.Request) (string, bool, bool) {
	if actor, ok := authorize(mm, r); ok && len(r.Header.Get("X-Manager-Key")) >= strongKeyMin {
		return actor, true, false
	}
	return "", false, true
}

// Count failures by transport peer. Forwarded headers may be supplied by callers.
func (m *Manager) authenticate(mm config.ModelManagerConfig, r *http.Request) (string, bool, bool) {
	m.authMu.Lock()
	defer m.authMu.Unlock()
	if m.failures == nil {
		m.failures = map[string]authWindow{}
	}
	ip, now := remoteHost(r), time.Now()
	a, known := m.failures[ip]
	if !known && len(m.failures) >= 4096 {
		for k, w := range m.failures {
			if now.After(w.until) {
				delete(m.failures, k)
			}
		}
		if len(m.failures) >= 4096 {
			return strongKeyOnly(mm, r)
		}
	}
	if !now.Before(a.until) {
		a = authWindow{until: now.Add(time.Minute)}
	}
	if a.count >= 10 {
		return strongKeyOnly(mm, r)
	}
	actor, ok := authorize(mm, r)
	if !ok {
		a.count++
		m.failures[ip] = a
	}
	return actor, ok, false
}
