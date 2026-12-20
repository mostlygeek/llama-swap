//go:build !linux

package modelmanager

func openFileIdentities() map[fileIdentity]bool { return map[fileIdentity]bool{} }
