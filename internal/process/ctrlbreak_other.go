//go:build !windows

package process

import "errors"

// SendCtrlBreak is only implemented on Windows. Elsewhere upstreams are stopped
// with SIGTERM.
func SendCtrlBreak(uint) error {
	return errors.New("sending Ctrl+Break is only supported on Windows")
}
