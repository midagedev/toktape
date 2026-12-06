package main

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// unlockPTY unlocks the slave of the master m and returns its path: the
// TIOCPTYGRANT, TIOCPTYUNLK and TIOCPTYGNAME ioctls that grantpt, unlockpt and
// ptsname are on macOS (the last fills a 128-byte name).
func unlockPTY(m *os.File) (string, error) {
	fd := int(m.Fd())
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
		return "", err
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
		return "", err
	}
	var name [128]byte
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&name[0]))); errno != 0 {
		return "", errno
	}
	n := 0
	for n < len(name) && name[n] != 0 {
		n++
	}
	return string(name[:n]), nil
}
