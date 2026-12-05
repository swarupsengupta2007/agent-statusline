//go:build windows

package hud

import (
	"os"
	"time"
	"unsafe"

	"github.com/mattn/go-isatty"
	"golang.org/x/sys/windows"
)

// x/sys/windows has no PeekNamedPipe wrapper.
var procPeekNamedPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

func stdHandle(fd int) windows.Handle {
	switch fd {
	case 0:
		return windows.Handle(os.Stdin.Fd())
	case 1:
		return windows.Handle(os.Stdout.Fd())
	case 2:
		return windows.Handle(os.Stderr.Fd())
	}
	return windows.InvalidHandle
}

func isConsole(h windows.Handle) bool {
	var mode uint32
	return windows.GetConsoleMode(h, &mode) == nil
}

// IsTTY reports whether fd is a console, or a Cygwin/MSYS pty (mintty, Git
// Bash). NUL is a character device but not a terminal, hence the mode check.
func IsTTY(fd int) bool {
	h := stdHandle(fd)
	return isConsole(h) || isatty.IsCygwinTerminal(uintptr(h))
}

// Winsize returns (rows, cols) of the console window, or zeros when fd is not
// a console output handle (a mintty pty has no API for it; $COLUMNS covers it).
func Winsize(fd int) (int, int) {
	var info windows.ConsoleScreenBufferInfo
	if windows.GetConsoleScreenBufferInfo(stdHandle(fd), &info) != nil {
		return 0, 0
	}
	return int(info.Window.Bottom-info.Window.Top) + 1, int(info.Window.Right-info.Window.Left) + 1
}

// StdinReady waits up to timeout for stdin to have input or reach EOF.
//
// Windows has no poll() for pipes (select() only takes sockets, which broke the
// Python renderer's payload read), so a pipe is peeked until data arrives, the
// writer closes it (EOF counts as ready, as POLLHUP does on unix), or the
// timeout passes. Claude Code writes the payload and closes the pipe, so this
// returns at once there, while a silent pipe still falls back to an empty
// render after the timeout.
func StdinReady(timeout time.Duration) bool {
	h := stdHandle(0)
	ft, err := windows.GetFileType(h)
	if err != nil {
		return false
	}
	switch ft {
	case windows.FILE_TYPE_DISK:
		return true
	case windows.FILE_TYPE_CHAR:
		if !isConsole(h) {
			return true // NUL: reads EOF immediately
		}
		ev, err := windows.WaitForSingleObject(h, uint32(timeout.Milliseconds()))
		return err == nil && ev == windows.WAIT_OBJECT_0
	case windows.FILE_TYPE_PIPE:
		deadline := time.Now().Add(timeout)
		for {
			var avail uint32
			if ok, _, err := procPeekNamedPipe.Call(uintptr(h), 0, 0, 0, uintptr(unsafe.Pointer(&avail)), 0); ok == 0 {
				// BROKEN_PIPE is EOF: ready. A pipe that cannot be peeked
				// (Wine's passthrough of a host pipe answers NOT_SUPPORTED) is
				// read plainly, as the Python renderer's Windows fix did, rather
				// than dropping a payload that is there. Only a bad handle is
				// "no input".
				return err != windows.ERROR_INVALID_HANDLE
			}
			if avail > 0 {
				return true
			}
			if !time.Now().Before(deadline) {
				return false
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return false
}

// Cbreak stops the console echoing Enter into a HUD pane; call the result to
// undo it. It does nothing when stdin is not a console.
func Cbreak() func() {
	h := stdHandle(0)
	var old uint32
	if windows.GetConsoleMode(h, &old) != nil {
		return func() {}
	}
	if windows.SetConsoleMode(h, old&^(windows.ENABLE_ECHO_INPUT|windows.ENABLE_LINE_INPUT)) != nil {
		return func() {}
	}
	return func() { _ = windows.SetConsoleMode(h, old) }
}

// readStdin discards pending input. A console is flushed rather than read: its
// handle also signals on focus and mouse events, and a ReadFile after one of
// those would block until the next key press.
func readStdin(buf []byte) (int, error) {
	if h := stdHandle(0); isConsole(h) {
		if err := windows.FlushConsoleInputBuffer(h); err != nil {
			return 0, err
		}
		return 1, nil
	}
	return os.Stdin.Read(buf)
}

// PidAlive reports whether pid is a running process we can query.
func PidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	const stillActive = 259
	return windows.GetExitCodeProcess(h, &code) == nil && code == stillActive
}
