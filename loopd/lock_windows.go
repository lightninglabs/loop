package loopd

import (
	"errors"
	"math"
	"os"

	"golang.org/x/sys/windows"
)

// lockedRange returns the position of the single byte that is locked. Windows
// doesn't let other processes access a locked range, so the byte is far beyond
// the end of the file and the lock never affects access to its content.
func lockedRange() *windows.Overlapped {
	return &windows.Overlapped{
		Offset:     math.MaxUint32,
		OffsetHigh: math.MaxUint32,
	}
}

// tryLockFile takes an exclusive lock on the file without waiting for it. It
// returns errFileLocked if the file is locked through another file handle.
func tryLockFile(file *os.File) error {
	err := windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|
			windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, lockedRange(),
	)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errFileLocked
	}

	return err
}

// unlockFile releases the lock taken by tryLockFile.
func unlockFile(file *os.File) error {
	return windows.UnlockFileEx(
		windows.Handle(file.Fd()), 0, 1, 0, lockedRange(),
	)
}
