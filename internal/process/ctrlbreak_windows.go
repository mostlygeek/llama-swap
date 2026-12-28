//go:build windows

package process

import (
	"errors"
	"fmt"
	"math"
	"syscall"

	"golang.org/x/sys/windows"
)

var (
	kernel32                  = windows.NewLazySystemDLL("kernel32.dll")
	procAttachConsole         = kernel32.NewProc("AttachConsole")
	procFreeConsole           = kernel32.NewProc("FreeConsole")
	procSetConsoleCtrlHandler = kernel32.NewProc("SetConsoleCtrlHandler")
)

// SendCtrlBreak sends CTRL_BREAK_EVENT to every process attached to the console
// of pid, the closest Windows has to SIGTERM for a process group.
//
// Console events only reach the sender's own console, and each upstream has a
// hidden one of its own. The calling process therefore gives up its console for
// that one, so this is only for a process that exits right after, such as a
// cmdStop.
func SendCtrlBreak(pid uint) error {
	// Process IDs are 32-bit, and a larger value would be cut down to another
	// process's ID.
	if pid > math.MaxUint32 {
		return errors.New("process ID is out of range")
	}
	// Fails when there is no console to give up, which is fine.
	_, _, _ = procFreeConsole.Call()
	if ok, _, err := procAttachConsole.Call(uintptr(pid)); ok == 0 {
		return fmt.Errorf("AttachConsole: %w", err)
	}
	// This process is attached too, so it has to survive its own event.
	ignore := syscall.NewCallback(func(uintptr) uintptr { return 1 })
	if ok, _, err := procSetConsoleCtrlHandler.Call(ignore, 1); ok == 0 {
		return fmt.Errorf("SetConsoleCtrlHandler: %w", err)
	}
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, 0); err != nil {
		return fmt.Errorf("GenerateConsoleCtrlEvent: %w", err)
	}
	return nil
}
