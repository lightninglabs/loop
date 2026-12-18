package loopd

import (
	"testing"

	"github.com/lightninglabs/loop/looprpc"
	"github.com/stretchr/testify/require"
)

// TestScreeningPermissionsAreSeparate checks that a macaroon baked for a
// screening service, with only the permissions of ScreenLoopOutHtlcs, cannot
// call any other RPC, such as LoopOut or SweepHtlc. It also checks that no
// other RPC requires those permissions, so a loop out macaroon cannot open
// the screening stream.
func TestScreeningPermissionsAreSeparate(t *testing.T) {
	t.Parallel()

	const screen = "/looprpc.SwapClient/ScreenLoopOutHtlcs"

	screenOps, ok := looprpc.RequiredPermissions[screen]
	require.True(t, ok)
	require.NotEmpty(t, screenOps)

	granted := make(map[string]bool)
	for _, op := range screenOps {
		granted[op.Entity+":"+op.Action] = true
	}

	for method, ops := range looprpc.RequiredPermissions {
		if method == screen {
			continue
		}

		allGranted := true
		for _, op := range ops {
			key := op.Entity + ":" + op.Action
			require.Falsef(t, granted[key], "%v also requires %v",
				method, key)

			if !granted[key] {
				allGranted = false
			}
		}
		require.Falsef(t, allGranted, "screening permissions also "+
			"allow %v", method)
	}
}
