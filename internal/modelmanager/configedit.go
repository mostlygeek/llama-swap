package modelmanager

// Changing the config file on disk: wait for an idle server, validate the
// new text, keep a backup, reload and wait until the reload is attached.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

type configChange struct {
	task   *Task
	ctx    context.Context
	action string
	edit   func(raw []byte) ([]byte, error)
	check  func(config.Config) error // on the candidate before writing
	done   func(config.Config) bool  // on the reloaded config
	detail map[string]any
}

// waitIdle blocks until no model is loaded and no request is in flight.
func (m *Manager) waitIdle(ctx context.Context, t *Task) (func(), error) {
	if diskTask(t.Kind) {
		m.queue.yieldDisk(t)
	}
	select {
	case m.configTaskSem <- struct{}{}:
		m.configTaskOwner.Store(t)
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		if owner := m.configTaskOwner.Load(); owner != nil {
			m.queue.update(t, func(t *Task) { t.Message = "waiting for configuration task: " + owner.Title })
		}
		select {
		case m.configTaskSem <- struct{}{}:
			m.configTaskOwner.Store(t)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	release := func() {
		m.configTaskOwner.CompareAndSwap(t, nil)
		<-m.configTaskSem
	}
	for {
		why := m.idle()
		if why == "" {
			if err := ctx.Err(); err != nil {
				release()
				return nil, err
			}
			return release, nil
		}
		m.queue.update(t, func(t *Task) { t.Message = "waiting for the server to be idle; " + why })
		select {
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// changeConfig applies c to the config file and returns the backup path.
func (m *Manager) changeConfig(actor string, c configChange) (string, error) {
	if m.configPath == "" {
		return "", errors.New("changing the config needs -config")
	}
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	realPath, err := filepath.EvalSymlinks(m.configPath)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(realPath)
	if err != nil {
		return "", err
	}
	newRaw, err := c.edit(raw)
	if err != nil {
		return "", err
	}
	cfg, err := m.loadCandidate(realPath, newRaw)
	if err != nil {
		return "", err
	}
	if err := c.check(cfg); err != nil {
		return "", err
	}
	if why := m.idle(); why != "" {
		return "", fmt.Errorf("config not changed, %s", why)
	}
	if c.ctx != nil && c.ctx.Err() != nil {
		return "", c.ctx.Err()
	}
	generation := m.version()
	backup, err := backupConfig(realPath, raw)
	if err != nil {
		return "", err
	}
	// An edit saved by hand since the read would be lost, and the backup
	// would not hold it either.
	same := m.sameConfig(realPath, raw)
	if err := same(); err != nil {
		os.Remove(backup)
		return "", err
	}
	if c.ctx != nil && c.ctx.Err() != nil {
		return "", discardConfigBackup(backup, c.ctx.Err())
	}
	// Serialize cancellation and the commit point under the queue lock.
	if c.task != nil {
		m.queue.mu.Lock()
		if err := c.ctx.Err(); err != nil {
			m.queue.mu.Unlock()
			return "", discardConfigBackup(backup, err)
		}
		c.task.Committing = true
		c.task.Result = map[string]string{"backup": backup}
		c.task.Message = "applying configuration and waiting for reload"
		m.queue.mu.Unlock()
	}
	if err := writeFileAtomic(realPath, newRaw, same); err != nil {
		os.Remove(backup)
		if c.task != nil {
			m.queue.update(c.task, func(t *Task) { t.Result = nil })
		}
		return "", err
	}
	detail := map[string]any{"backup": backup}
	for k, v := range c.detail {
		detail[k] = v
	}
	m.audit(actor, c.action, detail)
	return backup, m.awaitReload(generation, func(cur config.Config) bool {
		return reflect.DeepEqual(cur.ModelManager, cfg.ModelManager) && reflect.DeepEqual(cur.Routing, cfg.Routing) && c.done(cur)
	})
}

func discardConfigBackup(path string, cause error) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(cause, fmt.Errorf("remove config backup %s: %w", path, err))
	}
	return cause
}

func backupConfig(path string, raw []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".bak-manager-"+time.Now().Format("20060102-150405")+"-*")
	if err != nil {
		return "", err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		// A partial backup could be mistaken for a usable one.
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
func (m *Manager) version() uint64 { m.mu.RLock(); defer m.mu.RUnlock(); return m.generation }
func (m *Manager) awaitReload(generation uint64, done func(config.Config) bool) error {
	if m.reload != nil {
		go m.reload()
	}
	for i := 0; ; i++ {
		m.mu.RLock()
		cur, version := m.cfg, m.generation
		m.mu.RUnlock()
		if version > generation && done(cur) {
			return nil
		}
		if i == 60 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.New("config changed but the server did not reload")
}

// removeModels deletes the models' entries and their group memberships,
// keeping every other line of the file as it is.
func removeModels(raw []byte, ids []string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("config is not a single YAML mapping")
	}
	root := doc.Content[0]
	lines := strings.SplitAfter(string(raw), "\n")
	nLines := len(lines) + 2
	if nLines < len(lines) {
		return nil, errors.New("config too large to parse")
	}
	drop := make([]bool, nLines)
	// A key's block starts at the comments right above it.
	start := func(line int) int {
		for line > 1 && strings.HasPrefix(strings.TrimSpace(lines[line-2]), "#") {
			line--
		}
		return line
	}
	models := child(root, "models")
	if models == nil || models.Kind != yaml.MappingNode || models.Style&yaml.FlowStyle != 0 {
		return nil, errors.New("models must be a block mapping")
	}
	// The block of the last model ends where the next top-level key starts.
	end := len(lines) + 1
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "models" && i+2 < len(root.Content) {
			end = start(root.Content[i+2].Line)
		}
	}
	for _, id := range ids {
		found := false
		for i := 0; i+1 < len(models.Content); i += 2 {
			if models.Content[i].Value != id {
				continue
			}
			found = true
			to := end
			if i+2 < len(models.Content) {
				to = start(models.Content[i+2].Line)
			}
			for l := start(models.Content[i].Line); l < to; l++ {
				drop[l] = true
			}
		}
		if !found {
			return nil, fmt.Errorf("model %s is not in the config file", id)
		}
	}
	if selectors := child(root, "selectors"); selectors != nil && selectors.Kind == yaml.MappingNode {
		sectionEnd := len(lines) + 1
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value == "selectors" && i+2 < len(root.Content) {
				sectionEnd = start(root.Content[i+2].Line)
			}
		}
		for i := 0; i+1 < len(selectors.Content); i += 2 {
			key, value := selectors.Content[i], selectors.Content[i+1]
			strategy := child(value, "strategy")
			targets := child(value, "targets")
			if strategy == nil || strategy.Value != config.SelectorStrategyFit || targets == nil {
				continue
			}
			remaining := make([]string, 0, len(targets.Content))
			for _, target := range targets.Content {
				if slices.Contains(ids, target.Value) {
					if targets.Style&yaml.FlowStyle != 0 {
						return nil, fmt.Errorf("selector %s uses flow-style targets; cannot safely remove a target", key.Value)
					}
					drop[target.Line] = true
				} else {
					remaining = append(remaining, target.Value)
				}
			}
			if len(remaining) == len(targets.Content) {
				continue
			}
			if len(remaining) == 0 {
				to := sectionEnd
				if i+2 < len(selectors.Content) {
					to = start(selectors.Content[i+2].Line)
				}
				for line := start(key.Line); line < to; line++ {
					drop[line] = true
				}
			} else if targets.Style&yaml.FlowStyle != 0 {
				return nil, fmt.Errorf("selector %s uses flow-style targets; cannot safely remove a target", key.Value)
			}
		}
	}
	if groups := groupsNode(root); groups != nil {
		for i := 1; i < len(groups.Content); i += 2 {
			members := child(groups.Content[i], "members")
			if members == nil {
				continue
			}
			for _, item := range members.Content {
				if !slices.Contains(ids, item.Value) {
					continue
				}
				if members.Style&yaml.FlowStyle != 0 {
					return nil, fmt.Errorf("group %s lists members in flow style; edit it by hand", groups.Content[i-1].Value)
				}
				drop[item.Line] = true
			}
		}
	}
	// hooks.on_startup.preload must not name a model that no longer exists.
	if preload := child(child(child(root, "hooks"), "on_startup"), "preload"); preload != nil {
		for _, item := range preload.Content {
			if !slices.Contains(ids, item.Value) {
				continue
			}
			if preload.Style&yaml.FlowStyle != 0 {
				return nil, errors.New("hooks.on_startup.preload is in flow style; edit it by hand")
			}
			drop[item.Line] = true
		}
	}
	var out strings.Builder
	for i, l := range lines {
		if !drop[i+1] {
			out.WriteString(l)
		}
	}
	newRaw := []byte(out.String())

	// The result must equal the old document minus exactly those entries.
	var want, got map[string]any
	if err := yaml.Unmarshal(raw, &want); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(newRaw, &got); err != nil {
		return nil, fmt.Errorf("edited YAML does not parse: %w", err)
	}
	if ms, ok := want["models"].(map[string]any); ok {
		for _, id := range ids {
			delete(ms, id)
		}
		if len(ms) == 0 { // an emptied block parses as null
			want["models"] = nil
		}
	}
	if selectors, ok := want["selectors"].(map[string]any); ok {
		originallyPopulated := len(selectors) > 0
		for name, rawSelector := range selectors {
			selector, ok := rawSelector.(map[string]any)
			if !ok || selector["strategy"] != config.SelectorStrategyFit {
				continue
			}
			targets, ok := selector["targets"].([]any)
			if !ok {
				continue
			}
			targets = slices.DeleteFunc(targets, func(v any) bool { target, _ := v.(string); return slices.Contains(ids, target) })
			if len(targets) == 0 {
				delete(selectors, name)
			} else {
				selector["targets"] = targets
			}
		}
		if len(selectors) == 0 && originallyPopulated {
			want["selectors"] = nil
		}
	}
	if gs := groupMap(want); gs != nil {
		for _, g := range gs {
			if gm, ok := g.(map[string]any); ok {
				if list, ok := gm["members"].([]any); ok {
					if len(list) == 0 {
						continue
					}
					list = slices.DeleteFunc(list, func(v any) bool { s, _ := v.(string); return slices.Contains(ids, s) })
					gm["members"] = list
					if len(list) == 0 {
						gm["members"] = nil
					}
				}
			}
		}
	}
	if h, ok := want["hooks"].(map[string]any); ok {
		if s, ok := h["on_startup"].(map[string]any); ok {
			if list, ok := s["preload"].([]any); ok && len(list) > 0 {
				list = slices.DeleteFunc(list, func(v any) bool { s, _ := v.(string); return slices.Contains(ids, s) })
				s["preload"] = list
				if len(list) == 0 {
					s["preload"] = nil
				}
			}
		}
	}
	if !reflect.DeepEqual(want, got) {
		return nil, errors.New("removing the models would change other parts of the config; edit it by hand")
	}
	return newRaw, nil
}
