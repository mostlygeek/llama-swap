package modelmanager

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/mostlygeek/llama-swap/internal/config"
)

var errOutside = errors.New("path escapes the allowed directory")

// targetPath maps repo/file into an allowed dir and proves the result stays
// inside it after resolving symlinks of every existing ancestor.
// An empty repo means file is relative to the disk root: a model that was
// copied there by hand rather than downloaded by the manager.
func targetPath(dir config.ModelManagerDir, repo, file string) (string, error) {
	if (repo != "" && !validRepo(repo)) || !validRepoPath(file) {
		return "", errors.New("invalid repo or file name")
	}
	return pathIn(dir, path.Join(repo, file))
}

// localTargetPath is targetPath for a file already on the disk, which may
// have been copied there by hand under any name, spaces included.
func localTargetPath(dir config.ModelManagerDir, repo, file string) (string, error) {
	rel := file
	if repo != "" {
		rel = repo + "/" + file
	}
	parts := strings.Split(rel, "/")
	if file == "" || len(rel) > 400 || len(parts) > 8 || strings.ContainsAny(rel, "$\\\"'`") || strings.ContainsFunc(rel, unicode.IsControl) {
		return "", errors.New("invalid file name")
	}
	for _, s := range parts {
		if s == "" || s == "." || s == ".." || len(s) > 255 {
			return "", errors.New("invalid file name")
		}
	}
	return pathIn(dir, rel)
}

func pathIn(dir config.ModelManagerDir, rel string) (string, error) {
	root, err := filepath.EvalSymlinks(dir.Path)
	if err != nil {
		return "", err
	}
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := withinResolved(root, p); err != nil {
		return "", err
	}
	return p, nil
}

// withinResolved checks p and the nearest existing ancestor of p, with
// symlinks resolved, against root (itself already resolved).
func withinResolved(root, p string) error {
	if err := within(root, p); err != nil {
		return err
	}
	existing := p
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return err
	}
	return within(root, resolved)
}

func within(root, p string) error {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return errOutside
	}
	return nil
}

type DirInfo struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Path      string `json:"path"`
	FreeBytes int64  `json:"freeBytes"`
	Total     int64  `json:"totalBytes"`
	Error     string `json:"error,omitempty"`
}

func dirInfos(cfg config.ModelManagerConfig) []DirInfo {
	out := make([]DirInfo, 0, len(cfg.Dirs))
	for _, d := range cfg.Dirs {
		di := DirInfo{ID: d.ID, Label: d.Label, Path: d.Path}
		free, total, err := diskSpace(d.Path)
		if err != nil {
			di.Error = err.Error()
		}
		di.FreeBytes, di.Total = free, total
		out = append(out, di)
	}
	return out
}

func findDir(cfg config.ModelManagerConfig, id string) (config.ModelManagerDir, bool) {
	for _, d := range cfg.Dirs {
		if d.ID == id {
			return d, true
		}
	}
	return config.ModelManagerDir{}, false
}

// LocalModel is a GGUF found in an allowed dir (first shard only, no .part).
type LocalModel struct {
	Dir        string   `json:"dir"`
	Path       string   `json:"path"`
	Paths      []string `json:"paths,omitempty"`
	Size       int64    `json:"size"`  // all parts of a split model
	Parts      int      `json:"parts"` // files on disk (1 unless split)
	Missing    int      `json:"missing"`
	MMProj     bool     `json:"mmproj"`
	Registered []string `json:"registered"` // model IDs whose cmd references it
}

func scanLocal(cfg config.Config) []LocalModel {
	var out []LocalModel
	used, _ := filesInUse(cfg)
	for _, d := range cfg.ModelManager.Dirs {
		root, err := filepath.EvalSymlinks(d.Path)
		if err != nil {
			continue
		}
		if d.Kind == "assets" {
			known := map[fileIdentity]bool{}
			ids := make([]string, 0, len(cfg.Models))
			for id := range cfg.Models {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			for _, id := range ids {
				files := modelAssetsInDir(cfg.Models[id], d)
				if len(files) == 0 {
					continue
				}
				lm := LocalModel{Dir: d.ID, Registered: []string{id}}
				for _, file := range files {
					info, err := os.Stat(file)
					if err != nil || !info.Mode().IsRegular() {
						continue
					}
					known[identityOf(file, info)] = true
					rel, _ := filepath.Rel(root, file)
					lm.Paths = append(lm.Paths, filepath.Join(d.Path, rel))
					lm.Size += info.Size()
					lm.Parts++
				}
				if len(lm.Paths) > 0 {
					lm.Path = lm.Paths[0]
					out = append(out, lm)
				}
			}
			_ = filepath.WalkDir(root, func(file string, entry fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil
				}
				if entry.IsDir() {
					if rel, _ := filepath.Rel(root, file); strings.Count(rel, string(filepath.Separator)) >= 7 {
						return filepath.SkipDir
					}
					return nil
				}
				if !entry.Type().IsRegular() {
					return nil
				}
				info, err := os.Stat(file)
				if err != nil || known[identityOf(file, info)] {
					return nil
				}
				rel, _ := filepath.Rel(root, file)
				display := filepath.Join(d.Path, rel)
				out = append(out, LocalModel{Dir: d.ID, Path: display, Paths: []string{display}, Size: info.Size(), Parts: 1, Registered: registeredByUsage(cfg, file, used)})
				return nil
			})
			continue
		}
		_ = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if e.IsDir() {
				// As deep as a download can go: owner/repo and a file path of up to six parts.
				if rel, _ := filepath.Rel(root, p); strings.Count(rel, string(filepath.Separator)) >= 7 {
					return filepath.SkipDir
				}
				return nil
			}
			if !e.Type().IsRegular() {
				return nil
			}
			name := e.Name()
			if !strings.HasSuffix(strings.ToLower(name), ".gguf") {
				return nil
			}
			if m := shardRe.FindStringSubmatch(name); m != nil && m[1] != "00001" {
				return nil
			}
			files, err := shardPaths(p)
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			display := filepath.Join(d.Path, rel)
			lm := LocalModel{Dir: d.ID, Path: display, MMProj: strings.Contains(strings.ToLower(name), "mmproj"), Registered: registeredByUsage(cfg, p, used)}
			for _, f := range files {
				if fi, err := os.Lstat(f); err == nil && fi.Mode().IsRegular() {
					lm.Size += fi.Size()
					lm.Parts++
				} else {
					lm.Missing++
				}
			}
			out = append(out, lm)
			return nil
		})
	}
	return out
}

// registeredBy lists the model IDs whose command or env references path.
func registeredBy(cfg config.Config, path string) []string {
	used, _ := filesInUse(cfg)
	return registeredByUsage(cfg, path, used)
}

func registeredByUsage(cfg config.Config, path string, used map[fileIdentity][]string) []string {
	var ids []string
	seen := map[string]bool{}
	for id, mc := range cfg.Models {
		if len(matchPath(modelArgs(mc), path)) > 0 {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	if info, err := os.Stat(path); err == nil {
		for _, id := range used[identityOf(path, info)] {
			if !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	}
	sort.Strings(ids)
	return ids
}

func modelsUsingPath(cfg config.Config, path string) ([]string, error) {
	ids := registeredBy(cfg, path)
	used, uncertain := filesInUse(cfg)
	if len(uncertain) > 0 {
		return ids, fmt.Errorf("cannot verify model usage at %s", uncertain[0])
	}
	if info, err := os.Stat(path); err == nil {
		for _, id := range used[identityOf(path, info)] {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	} else if !os.IsNotExist(err) {
		return ids, err
	}
	sort.Strings(ids)
	return ids, nil
}

// pathArg holds a path argument as written and as an absolute path.
type pathArg struct{ raw, abs string }

// commandArgs returns the path arguments of cmd.
func commandArgs(cmd string) []pathArg {
	args, _ := config.SanitizeCommand(cmd)
	var out []pathArg
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			_, arg, _ = strings.Cut(arg, "=")
		}
		out = append(out, pathValues(arg)...)
	}
	return out
}

// modelArgs adds the values of mc's env to its command's path arguments:
// llama-server also reads its model from LLAMA_ARG_MODEL and the like.
func modelArgs(mc config.ModelConfig) []pathArg {
	out := commandArgs(mc.Cmd)
	for _, e := range mc.Env {
		_, v, _ := strings.Cut(e, "=")
		out = append(out, pathValues(v)...)
	}
	return out
}

// pathValues returns arg if it looks like a path, and the parts of a
// comma-separated list (--shard a.gguf,b.gguf).
func pathValues(arg string) []pathArg {
	vals := []string{arg}
	if strings.Contains(arg, ",") {
		vals = append(vals, strings.Split(arg, ",")...)
	}
	var out []pathArg
	for _, v := range vals {
		if v != "" && (filepath.IsAbs(v) || strings.HasSuffix(strings.ToLower(v), ".gguf")) {
			if a, err := filepath.Abs(v); err == nil {
				out = append(out, pathArg{v, a})
			}
		}
	}
	return out
}

// fileArgs returns the arguments of cmd, as written, that name path.
func fileArgs(cmd, path string) []string { return matchPath(commandArgs(cmd), path) }

func matchPath(args []pathArg, path string) []string {
	var fi os.FileInfo
	var out []string
	for _, arg := range args {
		if filepath.Clean(arg.abs) == filepath.Clean(path) {
			out = append(out, arg.raw)
			continue
		}
		if fi == nil {
			fi, _ = os.Stat(path)
		}
		if other, err := os.Stat(arg.abs); err == nil && fi != nil && os.SameFile(fi, other) {
			out = append(out, arg.raw)
		}
	}
	return out
}
func referencesFile(cmd, path string) bool { return len(fileArgs(cmd, path)) > 0 }
func usesDirectory(mc config.ModelConfig, dir string) bool {
	root, _ := filepath.EvalSymlinks(dir)
	for _, a := range modelArgs(mc) {
		arg := a.abs
		if within(dir, arg) == nil {
			return true
		}
		if real, err := filepath.EvalSymlinks(arg); err == nil && root != "" && within(root, real) == nil {
			return true
		}
	}
	return false
}

// existingDir returns path or its nearest existing parent: the filesystem a
// file created under path lands on, which may be a mount below a disk's root.
func existingDir(path string) string {
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}

func checkSpace(path string, need int64, margin float64) error {
	free, total, err := diskSpace(path)
	if err != nil {
		return err
	}
	if need < 0 || float64(free-need) < float64(total)*margin/100 {
		return errors.New("insufficient free space at task start")
	}
	return nil
}
