package loopd

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// lockHelperEnv selects what TestLockHelperProcess does.
	lockHelperEnv = "LOOPD_TEST_LOCK_HELPER"

	// lockHelperHold makes the helper lock the data directory passed to it
	// and hold the lock until its stdin is closed.
	lockHelperHold = "hold"

	// lockHelperRun makes the helper run loopd with the arguments passed to
	// it.
	lockHelperRun = "run"

	// lockTestNetwork is the network that the tests configure.
	lockTestNetwork = string(lndclient.NetworkRegtest)

	// testLockTimeout is how long to wait for a lock to be released.
	testLockTimeout = 10 * time.Second

	// lockHelperTimeout is how long a helper process can run.
	lockHelperTimeout = time.Minute
)

// TestLockHelperProcess is not a test. Other tests run it in a new process.
func TestLockHelperProcess(t *testing.T) {
	switch os.Getenv(lockHelperEnv) {
	case lockHelperHold:
		lock, err := lockDataDir(flag.Arg(0))
		require.NoError(t, err)
		defer lock.release()

		fmt.Println("locked")
		_, _ = io.Copy(io.Discard, os.Stdin)

	case lockHelperRun:
		os.Args = append([]string{"loopd"}, flag.Args()...)
		require.NoError(t, Run(RPCConfig{}))

	default:
		t.Skip("only used as a helper process")
	}
}

// lockHelperCmd returns a command that runs TestLockHelperProcess in the given
// mode in a new process.
func lockHelperCmd(t *testing.T, mode string, args ...string) *exec.Cmd {
	t.Helper()

	args = append(
		[]string{"-test.run=^TestLockHelperProcess$", "--"}, args...,
	)
	ctx, cancel := context.WithTimeout(t.Context(), lockHelperTimeout)
	t.Cleanup(cancel)

	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), lockHelperEnv+"="+mode)

	return cmd
}

// requireLockedBy checks that the data directory can't be locked, and that the
// error names the directory and the PID of the process that holds the lock.
func requireLockedBy(t *testing.T, dataDir string, pid int) {
	t.Helper()

	_, err := lockDataDir(dataDir)
	require.ErrorContains(t, err, fmt.Sprintf("data directory %v is "+
		"already in use by another loopd process (PID %d,",
		dataDir, pid))
}

// TestLockDataDir checks that a data directory can be locked only once at a
// time and that other directories are independent of it.
func TestLockDataDir(t *testing.T) {
	loopDir := t.TempDir()
	mainnetDir := filepath.Join(loopDir, "mainnet")
	signetDir := filepath.Join(loopDir, "signet")
	require.NoError(t, os.Mkdir(mainnetDir, 0700))
	require.NoError(t, os.Mkdir(signetDir, 0700))

	mainnetLock, err := lockDataDir(mainnetDir)
	require.NoError(t, err)
	requireLockedBy(t, mainnetDir, os.Getpid())

	// Another network in the same loop directory is not affected.
	signetLock, err := lockDataDir(signetDir)
	require.NoError(t, err)
	defer signetLock.release()

	// The failed attempt must not have released the lock.
	requireLockedBy(t, mainnetDir, os.Getpid())

	mainnetLock.release()
	mainnetLock, err = lockDataDir(mainnetDir)
	require.NoError(t, err)
	mainnetLock.release()
}

// TestLockDataDirUnknownPID checks that the lock is respected even if the PID
// file has no valid PID.
func TestLockDataDirUnknownPID(t *testing.T) {
	dataDir := t.TempDir()
	lock, err := lockDataDir(dataDir)
	require.NoError(t, err)
	defer lock.release()

	require.NoError(t, os.Remove(filepath.Join(dataDir, pidFilename)))
	_, err = lockDataDir(dataDir)
	require.ErrorContains(t, err, "(PID unknown,")
}

// TestLockDataDirStalePID checks that the PID of an earlier process is not
// reported if the process that holds the lock is slow to store its PID.
func TestLockDataDirStalePID(t *testing.T) {
	dataDir := t.TempDir()
	pidPath := filepath.Join(dataDir, pidFilename)
	require.NoError(t, os.WriteFile(pidPath, []byte("999999999\n"), 0600))

	// Stop halfway through lockDataDir: the directory is locked, but the
	// PID file still has the PID of an earlier process.
	pidFile, err := openLocked(pidPath, 0)
	require.NoError(t, err)
	lockFile, err := openLocked(filepath.Join(dataDir, lockFilename), 0)
	require.NoError(t, err)
	defer closeLocked(lockFile)

	errChan := make(chan error, 1)
	go func() {
		_, err := lockDataDir(dataDir)
		errChan <- err
	}()

	select {
	case err := <-errChan:
		t.Fatalf("didn't wait for the PID: %v", err)
	case <-time.After(20 * lockRetryDelay):
	}

	require.NoError(t, writePID(pidFile))
	closeLocked(pidFile)
	require.ErrorContains(
		t, <-errChan, fmt.Sprintf("(PID %d,", os.Getpid()),
	)
}

// TestOpenLockedTimeout checks that waiting for a locked file is bounded.
func TestOpenLockedTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), pidFilename)
	file, err := openLocked(path, 0)
	require.NoError(t, err)
	defer closeLocked(file)

	_, err = openLocked(path, 2*lockRetryDelay)
	require.ErrorIs(t, err, errFileLocked)
}

// TestLockDataDirOtherProcess checks that a lock held by another process is
// reported with the PID of that process, and that the lock file it leaves
// behind when it is killed doesn't block the next start.
func TestLockDataDirOtherProcess(t *testing.T) {
	dataDir := t.TempDir()

	cmd := lockHelperCmd(t, lockHelperHold, dataDir)
	_, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	kill := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	defer kill()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "locked\n", line)

	requireLockedBy(t, dataDir, cmd.Process.Pid)

	// Kill the process, so that it has no chance to clean up.
	kill()
	require.FileExists(t, filepath.Join(dataDir, lockFilename))

	// Windows can take a while to drop the locks of a killed process.
	var lock *dataDirLock
	require.Eventually(t, func() bool {
		lock, err = lockDataDir(dataDir)

		return err == nil
	}, testLockTimeout, testLockTimeout/100)
	defer lock.release()
	requireLockedBy(t, dataDir, os.Getpid())
}

// TestRunDataDirLocked checks that loopd doesn't start, and doesn't touch the
// log file, if another process uses its data directory.
func TestRunDataDirLocked(t *testing.T) {
	for _, command := range []string{"", "view"} {
		t.Run("command "+strconv.Quote(command), func(t *testing.T) {
			loopDir := t.TempDir()
			dataDir := filepath.Join(loopDir, lockTestNetwork)
			require.NoError(t, os.Mkdir(dataDir, 0700))

			lock, err := lockDataDir(dataDir)
			require.NoError(t, err)
			defer lock.release()

			args := []string{
				"--network=" + lockTestNetwork,
				"--loopdir=" + loopDir,
			}
			if command != "" {
				args = append(args, command)
			}
			output, err := lockHelperCmd(
				t, lockHelperRun, args...,
			).CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(output), fmt.Sprintf(
				"data directory %v is already in use by "+
					"another loopd process (PID %d,",
				dataDir, os.Getpid()))
			require.NoFileExists(t, filepath.Join(
				loopDir, defaultLogDirname, lockTestNetwork,
				defaultLogFilename,
			))
		})
	}
}

// TestSubserverDataDirLock checks that a daemon that runs as a subserver
// respects the lock. If it fails to start, it must keep its own lock only if it
// can have left workers or databases behind.
func TestSubserverDataDirLock(t *testing.T) {
	setLogger(btclog.Disabled)

	t.Run("already locked", func(t *testing.T) {
		cfg := &Config{DataDir: t.TempDir()}
		lock, err := lockDataDir(cfg.DataDir)
		require.NoError(t, err)
		defer lock.release()

		err = New(cfg, nil).StartAsSubserver(nil, false)
		require.ErrorContains(t, err, "is already in use by another")
	})

	t.Run("clean failure", func(t *testing.T) {
		// There is no default swap server address for regtest.
		cfg := &Config{
			Network: lockTestNetwork, Server: &loopServerConfig{},
			DataDir: t.TempDir(),
		}
		err := New(cfg, nil).StartAsSubserver(nil, false)
		require.ErrorContains(t, err, "no swap server address")

		lock, err := lockDataDir(cfg.DataDir)
		require.NoError(t, err)
		lock.release()
	})

	t.Run("unclean failure", func(t *testing.T) {
		cfg := &Config{
			Network:         lockTestNetwork,
			Server:          &loopServerConfig{Host: "localhost:1"},
			DataDir:         t.TempDir(),
			DatabaseBackend: "invalid",
		}
		err := New(cfg, nil).StartAsSubserver(nil, false)
		require.ErrorContains(t, err, "unknown database backend")

		// The daemon is not referenced anymore. This must not make the
		// garbage collector close the lock file. The lock file is closed
		// asynchronously, so give that some time to happen.
		for range 5 {
			runtime.GC()
			time.Sleep(lockRetryDelay)
		}
		requireLockedBy(t, cfg.DataDir, os.Getpid())

		// Unlock the directory, so that it can be removed.
		retainedLocks.Range(func(key, _ any) bool {
			retainedLocks.Delete(key)
			key.(*dataDirLock).release()

			return true
		})
	})
}

// TestDaemonShutdownReleasesDataDirLock checks that a daemon that runs as a
// subserver has released its lock when it reports that it has stopped.
func TestDaemonShutdownReleasesDataDirLock(t *testing.T) {
	setLogger(btclog.Disabled)

	dataDir := t.TempDir()
	d := New(nil, nil)

	var err error
	d.dirLock, err = lockDataDir(dataDir)
	require.NoError(t, err)

	// The lock must cover the cleanup of everything in the directory.
	go d.handleRuntimeErrors(func() {
		_, err := lockDataDir(dataDir)
		assert.ErrorContains(t, err, "is already in use")
	})
	close(d.startupDone)
	d.Stop()
	require.NoError(t, <-d.ErrChan)

	lock, err := lockDataDir(dataDir)
	require.NoError(t, err)
	lock.release()
}
