package loopd

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/assets"
	"github.com/stretchr/testify/require"
)

// startupListener serves no connections and unblocks when shutdown closes it.
type startupListener struct {
	closed chan struct{}
	once   sync.Once
}

// Accept waits until the HTTP server closes its listener.
func (l *startupListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

// Close releases a pending Accept call exactly once.
func (l *startupListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// Addr supplies the listener identity expected by http.Server.
func (l *startupListener) Addr() net.Addr {
	return &net.TCPAddr{}
}

// TestDaemonShutdownWaitsForStartup forces shutdown before the REST server is
// assigned and verifies that the listener created afterward is still closed.
func TestDaemonShutdownWaitsForStartup(t *testing.T) {
	setLogger(btclog.Disabled)

	for _, runtimeFailure := range []bool{false, true} {
		name := "shutdown signal"
		if runtimeFailure {
			name = "runtime error"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := New(nil, nil)
				d.mainCtx, d.mainCtxCancel =
					context.WithCancel(t.Context())
				cleaned := false
				go d.handleRuntimeErrors(func() { cleaned = true })
				var wantErr error
				if runtimeFailure {
					wantErr = errors.New("manager stopped")
					d.internalErrChan <- wantErr
				} else {
					d.Stop()
				}
				synctest.Wait()
				require.NoError(t, d.mainCtx.Err())
				require.False(t, cleaned)

				// Startup still owns listener creation and wait-group
				// registration until it releases the startup barrier.
				listener := &startupListener{closed: make(chan struct{})}
				d.restServer = &http.Server{}
				served := make(chan error, 1)
				d.wg.Go(func() {
					served <- d.restServer.Serve(listener)
				})
				synctest.Wait()
				close(d.startupDone)
				synctest.Wait()

				require.ErrorIs(t, <-served, http.ErrServerClosed)
				require.ErrorIs(t, <-d.ErrChan, wantErr)
				require.ErrorIs(t, d.mainCtx.Err(), context.Canceled)
				require.True(t, cleaned)
			})
		})
	}
}

// TestDaemonShutdownManyRuntimeErrors checks that the daemon shuts down if more
// goroutines fail at the same time than fit into the internal error channel.
func TestDaemonShutdownManyRuntimeErrors(t *testing.T) {
	setLogger(btclog.Disabled)

	synctest.Test(t, func(t *testing.T) {
		d := New(nil, nil)
		wantErr := errors.New("lnd connection lost")

		// All goroutines fail before anybody reads the errors.
		for range 20 {
			d.wg.Go(func() { d.reportRuntimeErr(wantErr) })
		}
		synctest.Wait()

		close(d.startupDone)
		go d.handleRuntimeErrors(func() {})
		require.ErrorIs(t, <-d.ErrChan, wantErr)
	})
}

// TestDaemonStartupFailureReleasesBarrier covers failures before the runtime
// error handler starts, including the subserver path that has no web servers.
func TestDaemonStartupFailureReleasesBarrier(t *testing.T) {
	setLogger(btclog.Disabled)

	for _, subserver := range []bool{false, true} {
		name := "standalone"
		if subserver {
			name = "subserver"
		}
		t.Run(name, func(t *testing.T) {
			lndErr := errors.New("lnd connection failed")
			d := New(&Config{
				Network: "regtest", Server: &loopServerConfig{},
				DataDir: t.TempDir(),
			}, &ListenerCfg{
				getLnd: func(lndclient.Network, *lndConfig) (
					*lndclient.GrpcLndServices, error) {

					return nil, lndErr
				},
			})
			if subserver {
				require.ErrorContains(t, d.StartAsSubserver(nil, false),
					"no swap server address specified")
			} else {
				require.ErrorIs(t, d.Start(), lndErr)
			}
			select {
			case <-d.startupDone:
			default:
				t.Fatal("startup failure did not release shutdown")
			}
		})
	}
}

// TestDaemonClosesOnlyOwnLndConnection checks that a standalone daemon closes
// its connection to lnd when it stops, and that a daemon that runs as a
// subserver leaves the connection that it was given open.
func TestDaemonClosesOnlyOwnLndConnection(t *testing.T) {
	setLogger(btclog.Disabled)

	// There is no default swap server address for regtest, so startup fails
	// right after the daemon got its connection.
	const startErr = "no swap server address"
	lnd := &lndclient.GrpcLndServices{}
	newDaemon := func(t *testing.T) *Daemon {
		return New(&Config{
			Network: lockTestNetwork, Server: &loopServerConfig{},
			Tapd: &assets.TapdConfig{}, DataDir: t.TempDir(),
		}, &ListenerCfg{
			getLnd: func(lndclient.Network, *lndConfig) (
				*lndclient.GrpcLndServices, error) {

				return lnd, nil
			},
		})
	}

	t.Run("standalone", func(t *testing.T) {
		d := newDaemon(t)
		require.ErrorContains(t, d.Start(), startErr)
		require.NotNil(t, d.lndCleanup)

		closed := false
		d.lndCleanup = func() { closed = true }
		d.stop()
		require.True(t, closed)
	})

	t.Run("subserver", func(t *testing.T) {
		d := newDaemon(t)
		require.ErrorContains(
			t, d.StartAsSubserver(lnd, false), startErr,
		)

		// There is no connection behind this lnd client, so closing it
		// would panic.
		require.Panics(t, lnd.Close)
		require.NotPanics(t, d.stop)
	})
}
