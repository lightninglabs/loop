//go:build unix

package loopd

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryLockFile takes an exclusive lock on the file without waiting for it. It
// returns errFileLocked if the file is locked through another file descriptor.
func tryLockFile(file *os.File) error {
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case errors.Is(err, unix.EINTR):
			continue

		case errors.Is(err, unix.EWOULDBLOCK):
			return errFileLocked

		default:
			return err
		}
	}
}

// unlockFile releases the lock taken by tryLockFile.
func unlockFile(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}
