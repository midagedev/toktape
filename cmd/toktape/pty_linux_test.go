package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// unlockPTY unlocks the slave of the master m and returns its path: the
// TIOCSPTLCK and TIOCGPTN ioctls that grantpt, unlockpt and ptsname are on
// Linux.
func unlockPTY(m *os.File) (string, error) {
	fd := int(m.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		return "", err
	}
	n, err := unix.IoctlGetUint32(fd, unix.TIOCGPTN)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("/dev/pts/%d", n), nil
}
