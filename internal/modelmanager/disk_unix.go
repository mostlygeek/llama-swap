//go:build !windows

package modelmanager

import "github.com/mostlygeek/llama-swap/internal/hw"

func diskSpace(path string) (free, total int64, err error) {
	return hw.DiskSpace(path)
}
