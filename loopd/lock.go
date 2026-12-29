package loopd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// lockFilename is the name of the file that a running loopd keeps
	// locked in its data directory.
	lockFilename = "loopd.lock"

	// pidFilename is the name of the file with the PID of the process that
	// holds the lock. It is itself locked while it is written or read.
	pidFilename = "loopd.pid"

	// pidLockTimeout is how long to wait for access to the PID file. Other
	// processes lock it only for a moment while they start.
	pidLockTimeout = 5 * time.Second

	// lockRetryDelay is the time between attempts to lock a file.
	lockRetryDelay = 10 * time.Millisecond

	// maxPIDLen is more than the length of any PID in decimal form.
	maxPIDLen = 32

	// unknownPID replaces the PID in an error message if it is not known.
	unknownPID = "unknown"
)

var (
	// errFileLocked is returned by tryLockFile if the file is already
	// locked.
	errFileLocked = errors.New("file is already locked")

	// retainedLocks has the locks that are kept until the process exits as
	// its keys. The reference is needed, because the garbage collector
	// closes files that are not referenced anymore, which unlocks them.
	retainedLocks sync.Map
)

// dataDirLock is an exclusive lock on a data directory. The operating system
// drops the lock when the process exits, even if it crashes, so a lock file
// that is left behind never blocks the next start.
type dataDirLock struct {
	file *os.File
}

// lockDataDir locks the data directory, which must exist, for this process. The
// data directory is specific to a Bitcoin network, so instances that run on
// different networks don't block each other. If another process holds the lock,
// the returned error names the directory and the PID of that process.
func lockDataDir(dataDir string) (*dataDirLock, error) {
	// Hold the PID file while taking the lock and storing our PID, so that
	// a process that finds the directory locked waits for our PID instead
	// of reading the one of an earlier process. It can still read an old
	// PID if we are killed before we store ours: the system may unlock the
	// PID file a moment before the lock file.
	pidFile, err := openLocked(
		filepath.Join(dataDir, pidFilename), pidLockTimeout,
	)
	if errors.Is(err, errFileLocked) {
		return nil, dataDirInUseError(dataDir, unknownPID)
	}
	if err != nil {
		return nil, err
	}
	defer closeLocked(pidFile)

	lockFile, err := openLocked(filepath.Join(dataDir, lockFilename), 0)
	if errors.Is(err, errFileLocked) {
		return nil, dataDirInUseError(dataDir, readPID(pidFile))
	}
	if err != nil {
		return nil, err
	}

	if err := writePID(pidFile); err != nil {
		closeLocked(lockFile)

		return nil, fmt.Errorf("unable to write PID file: %w", err)
	}

	return &dataDirLock{file: lockFile}, nil
}

// retain keeps the data directory locked until the process exits. A later call
// of release does nothing.
func (l *dataDirLock) retain() {
	retainedLocks.Store(l, struct{}{})
}

// release unlocks the data directory. It does nothing if the lock is nil or
// retained. The lock file stays in place: if it was removed, a process that
// already opened it and a process that creates it anew could both get a lock.
func (l *dataDirLock) release() {
	if l == nil {
		return
	}
	if _, retained := retainedLocks.Load(l); retained {
		return
	}

	closeLocked(l.file)
}

// dataDirInUseError explains to the user that another process uses the data
// directory.
func dataDirInUseError(dataDir, pid string) error {
	return fmt.Errorf("data directory %v is already in use by another "+
		"loopd process (PID %v, standalone or embedded in "+
		"lightning-terminal). Two loopd processes can't share a data "+
		"directory, because they would interfere with each other's "+
		"swaps. Stop that process first, or start this one with a "+
		"different loop directory or network", dataDir, pid)
}

// openLocked opens the file, which is created if needed, and locks it. If the
// file is still locked by someone else after the timeout, the returned error
// wraps errFileLocked.
func openLocked(path string, timeout time.Duration) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	for {
		err = tryLockFile(file)
		if err == nil {
			return file, nil
		}

		if !errors.Is(err, errFileLocked) || time.Now().After(deadline) {
			_ = file.Close()

			return nil, fmt.Errorf("unable to lock %v: %w", path,
				err)
		}

		time.Sleep(lockRetryDelay)
	}
}

// closeLocked unlocks and closes a file returned by openLocked.
func closeLocked(file *os.File) {
	if err := unlockFile(file); err != nil {
		errorf("Error unlocking %v: %v", file.Name(), err)
	}
	if err := file.Close(); err != nil {
		errorf("Error closing %v: %v", file.Name(), err)
	}
}

// writePID replaces the content of the file with the PID of this process.
func writePID(file *os.File) error {
	if err := file.Truncate(0); err != nil {
		return err
	}

	_, err := file.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)

	return err
}

// readPID returns the PID stored in the file for use in an error message, or
// unknownPID if there is no valid PID.
func readPID(file *os.File) string {
	content, err := io.ReadAll(io.NewSectionReader(file, 0, maxPIDLen))
	if err != nil {
		return unknownPID
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		return unknownPID
	}

	return strconv.Itoa(pid)
}
