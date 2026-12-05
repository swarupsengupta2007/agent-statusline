//go:build !windows

package hud

import (
	"time"

	"golang.org/x/sys/unix"
)

// IsTTY reports whether fd is a terminal. /dev/null is a character device but
// not a terminal, which is why this is an ioctl and not a mode check.
func IsTTY(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

// Winsize returns (rows, cols), or zeros when fd is not a terminal.
func Winsize(fd int) (int, int) {
	ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0
	}
	return int(ws.Row), int(ws.Col)
}

// StdinReady polls stdin for input (or EOF) for up to timeout.
func StdinReady(timeout time.Duration) bool {
	fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(fds, int(timeout.Milliseconds()))
		if err == unix.EINTR {
			continue
		}
		return err == nil && n > 0 && fds[0].Revents&unix.POLLNVAL == 0
	}
}

// Cbreak stops the terminal echoing Enter into a HUD pane; call the result to
// undo it. It does nothing when stdin is not a terminal.
func Cbreak() func() {
	old, err := unix.IoctlGetTermios(0, unix.TCGETS)
	if err != nil {
		return func() {}
	}
	raw := *old
	raw.Lflag &^= unix.ECHO | unix.ICANON
	raw.Iflag &^= unix.ICRNL
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if unix.IoctlSetTermios(0, unix.TCSETSW, &raw) != nil {
		return func() {}
	}
	return func() { _ = unix.IoctlSetTermios(0, unix.TCSETSW, old) }
}

func readStdin(buf []byte) (int, error) { return unix.Read(0, buf) }

// PidAlive reports whether pid exists and can be signalled by us.
func PidAlive(pid int) bool {
	return pid > 0 && unix.Kill(pid, 0) == nil
}
