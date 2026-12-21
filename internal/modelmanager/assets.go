package modelmanager

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

type fileIdentity string

func identityOf(path string, info os.FileInfo) fileIdentity {
	if info == nil {
		return fileIdentity("path:" + filepath.Clean(path))
	}
	value := reflect.ValueOf(info.Sys())
	if value.IsValid() && value.Kind() == reflect.Pointer {
		value = value.Elem()
	}
	if value.IsValid() && value.Kind() == reflect.Struct {
		dev, ino := value.FieldByName("Dev"), value.FieldByName("Ino")
		if dev.IsValid() && ino.IsValid() {
			return fileIdentity(fmt.Sprintf("dev:%v:ino:%v", dev.Interface(), ino.Interface()))
		}
		volume, high, low := value.FieldByName("VolumeSerialNumber"), value.FieldByName("FileIndexHigh"), value.FieldByName("FileIndexLow")
		if volume.IsValid() && high.IsValid() && low.IsValid() {
			return fileIdentity(fmt.Sprintf("volume:%v:file:%v:%v", volume.Interface(), high.Interface(), low.Interface()))
		}
	}
	return fileIdentity(fmt.Sprintf("path:%s:size:%d:mtime:%d", filepath.Clean(path), info.Size(), info.ModTime().UnixNano()))
}

// filesInUse indexes every regular file reachable from expanded model command
// and environment paths. File identity follows symlinks and unifies hardlinks.
func filesInUse(cfg config.Config) (map[fileIdentity][]string, []string) {
	used := make(map[fileIdentity][]string)
	unverifiedSet := make(map[string]bool)
	ids := make([]string, 0, len(cfg.Models))
	for id := range cfg.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		model := cfg.Models[id]
		seen := map[fileIdentity]bool{}
		seenDirs := map[fileIdentity]bool{}
		var add func(string)
		add = func(path string) {
			info, err := os.Stat(path)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					unverifiedSet[filepath.Clean(path)] = true
				}
				return
			}
			if !info.IsDir() {
				if !info.Mode().IsRegular() {
					return
				}
				identity := identityOf(path, info)
				if !seen[identity] {
					used[identity] = append(used[identity], id)
					seen[identity] = true
				}
				return
			}
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					unverifiedSet[filepath.Clean(path)] = true
				}
				return
			}
			dirIdentity := identityOf(resolved, info)
			if seenDirs[dirIdentity] {
				return
			}
			seenDirs[dirIdentity] = true
			walkErr := filepath.WalkDir(resolved, func(name string, entry fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					if !errors.Is(walkErr, os.ErrNotExist) {
						unverifiedSet[filepath.Clean(name)] = true
					}
					return nil
				}
				if entry.IsDir() {
					return nil
				}
				target, err := filepath.EvalSymlinks(name)
				if err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						unverifiedSet[filepath.Clean(name)] = true
					}
					return nil
				}
				add(target)
				return nil
			})
			if walkErr != nil {
				unverifiedSet[filepath.Clean(resolved)] = true
			}
		}
		for _, arg := range modelArgs(model) {
			add(arg.abs)
			if strings.HasSuffix(strings.ToLower(arg.abs), ".gguf") {
				if parts, err := shardPaths(arg.abs); err == nil {
					for _, part := range parts {
						add(part)
					}
				}
			}
		}
	}
	for id := range used {
		sort.Strings(used[id])
	}
	unverified := make([]string, 0, len(unverifiedSet))
	for path := range unverifiedSet {
		unverified = append(unverified, path)
	}
	sort.Strings(unverified)
	return used, unverified
}

func modelsUsingFile(cfg config.Config, path string) ([]string, error) {
	cleanPath := filepath.Clean(path)
	if !filepath.IsAbs(cleanPath) || strings.Contains(cleanPath, "..") {
		return nil, errors.New("invalid path")
	}
	info, err := os.Stat(cleanPath)
	if err != nil {
		return nil, err
	}
	used, uncertain := filesInUse(cfg)
	if len(uncertain) > 0 {
		return nil, fmt.Errorf("cannot verify model files: %s", uncertain[0])
	}
	return used[identityOf(cleanPath, info)], nil
}

func ensureNoAssetSymlinks(folders []string) error {
	for _, folder := range folders {
		if err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("asset folder contains a symbolic link: %s", path)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
