//go:build !linux

package hw

func LocalStorage() []StorageMount {
	return nil
}
