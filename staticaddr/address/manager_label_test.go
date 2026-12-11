package address

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightninglabs/loop/labels"
	"github.com/stretchr/testify/require"
)

const testTreasuryLabel = "treasury"

// TestNewAddressLabels verifies that labels belong to individual receive
// addresses, not the shared root, and that change inherits the labels of the
// addresses it spends.
func TestNewAddressLabels(t *testing.T) {
	fixture := NewAddressManagerTestContext(t)
	manager := fixture.manager
	ctx := t.Context()
	var received []*AddressParameters

	for _, label := range []string{testTreasuryLabel, testTreasuryLabel, ""} {
		addr, _, err := manager.NewAddress(ctx, label)
		require.NoError(t, err)
		pkScript, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)
		params := manager.GetParameters(pkScript)
		require.NotNil(t, params)
		require.Equal(t, label, params.Label)
		for _, previous := range received {
			require.NotEqual(t, previous.ID, params.ID)
			require.NotEqual(t, previous.PkScript, params.PkScript)
		}
		received = append(received, params)
	}

	root, err := manager.EnsureStaticAddressRoot(ctx)
	require.NoError(t, err)
	require.Empty(t, root.Label)
	require.NoError(t, manager.UpdateStaticAddressLabel(
		ctx, root.PkScript, "legacy",
	))
	updatedRoot, err := manager.EnsureStaticAddressRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, "legacy", updatedRoot.Label)
	require.Empty(t, root.Label)

	// Change joins the distinct labels of the spent addresses in spend
	// order, skipping unlabeled and unknown ones.
	newLabeled := func(label string) []byte {
		addr, _, err := manager.NewAddress(ctx, label)
		require.NoError(t, err)
		pkScript, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)

		return pkScript
	}
	ops := newLabeled("ops")
	longA := newLabeled(strings.Repeat("a", labels.MaxLength/2))
	longB := newLabeled(strings.Repeat("b", labels.MaxLength/2))
	almostA := newLabeled(strings.Repeat("a", labels.MaxLength/2-1))
	almostC := newLabeled(strings.Repeat("c", labels.MaxLength/2-1))
	opsEU := newLabeled("ops, eu")
	treasury, unlabeled := received[0].PkScript, received[2].PkScript

	changeLabelTests := []struct {
		name  string
		spent [][]byte
		want  string
	}{
		{name: "no spent addresses", want: ""},
		{
			name:  "duplicate label",
			spent: [][]byte{treasury, received[1].PkScript},
			want:  testTreasuryLabel,
		},
		{
			name:  "unlabeled skipped",
			spent: [][]byte{unlabeled, treasury},
			want:  testTreasuryLabel,
		},
		{
			name:  "unknown skipped",
			spent: [][]byte{treasury, {0x51}},
			want:  testTreasuryLabel,
		},
		{
			name:  "spend order",
			spent: [][]byte{ops, treasury, ops},
			want:  "ops, treasury",
		},
		{
			name:  "label over limit dropped whole",
			spent: [][]byte{longA, longB},
			want:  strings.Repeat("a", labels.MaxLength/2),
		},
		{
			name:  "labels after limit dropped",
			spent: [][]byte{longA, ops, longB, treasury},
			want:  strings.Repeat("a", labels.MaxLength/2) + ", ops",
		},
		{
			// Labels are split on the separator, so a user label that
			// contains it is deduplicated part by part.
			name:  "user label containing separator",
			spent: [][]byte{opsEU, ops},
			want:  "ops, eu",
		},
		{
			name:  "exactly at limit",
			spent: [][]byte{almostA, almostC},
			want: strings.Repeat("a", labels.MaxLength/2-1) + ", " +
				strings.Repeat("c", labels.MaxLength/2-1),
		},
	}
	var change *AddressParameters
	for _, test := range changeLabelTests {
		change, err = manager.NewChangeAddress(ctx, test.spent)
		require.NoError(t, err, test.name)
		require.Equal(t, test.want, change.Label, test.name)
		require.NoError(t, labels.Validate(change.Label), test.name)
		require.Equal(t, test.want,
			manager.GetParameters(change.PkScript).Label, test.name)
	}

	// Spending change again with one of its source labels must not repeat
	// the labels it already inherited.
	change, err = manager.NewChangeAddress(ctx, [][]byte{ops, treasury})
	require.NoError(t, err)
	require.Equal(t, "ops, treasury", change.Label)
	for range 3 {
		change, err = manager.NewChangeAddress(
			ctx, [][]byte{change.PkScript, treasury},
		)
		require.NoError(t, err)
		require.Equal(t, "ops, treasury", change.Label)
	}

	for _, label := range []string{"operations", ""} {
		require.NoError(t, manager.UpdateStaticAddressLabel(
			ctx, received[0].PkScript, label,
		))
		require.Equal(t, label,
			manager.GetParameters(received[0].PkScript).Label)
		require.Equal(t, testTreasuryLabel,
			manager.GetParameters(received[1].PkScript).Label)
		require.Equal(t, testTreasuryLabel, received[0].Label)
	}

	// Rebuilding the index from SQL must restore each label independently.
	restarted, err := NewManager(manager.cfg, manager.currentHeight.Load())
	require.NoError(t, err)
	require.NoError(t, restarted.loadActiveAddresses(ctx))
	for _, params := range append(received, updatedRoot, change) {
		require.Equal(t, manager.GetParameters(params.PkScript).Label,
			restarted.GetParameters(params.PkScript).Label)
	}
	fixture.mockStaticAddressClient.AssertNumberOfCalls(
		t, "ServerNewAddress", 1,
	)
}

type failingLabelStore struct {
	Store

	err error
}

func (s *failingLabelStore) UpdateStaticAddressLabel(context.Context,
	[]byte, string) error {

	return s.err
}

// TestUpdateLabelStoreFailure verifies that failed writes do not publish new
// metadata to the active index.
func TestUpdateLabelStoreFailure(t *testing.T) {
	fixture := NewAddressManagerTestContext(t)
	manager := fixture.manager
	params, err := manager.NewReceiveAddress(t.Context(), "original")
	require.NoError(t, err)
	store := manager.cfg.Store
	writeErr := errors.New("label write failed")
	manager.cfg.Store = &failingLabelStore{Store: store, err: writeErr}

	err = manager.UpdateStaticAddressLabel(
		t.Context(), params.PkScript, "replacement",
	)
	require.ErrorIs(t, err, writeErr)
	require.Same(t, params, manager.GetParameters(params.PkScript))
	require.Equal(t, "original", params.Label)
	stored, err := store.GetAllStaticAddresses(t.Context())
	require.NoError(t, err)
	require.Equal(t, "original", stored[1].Label)
}

type blockingLabelStore struct {
	Store

	started chan struct{}
	release chan struct{}
}

func (s *blockingLabelStore) UpdateStaticAddressLabel(ctx context.Context,
	pkScript []byte, label string) error {

	close(s.started)
	select {
	case <-s.release:
		return s.Store.UpdateStaticAddressLabel(ctx, pkScript, label)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestLabelUpdateDoesNotBlockReads verifies that a pending SQL write does not
// block index lookups, and that publication leaves readers' snapshots intact.
func TestLabelUpdateDoesNotBlockReads(t *testing.T) {
	fixture := NewAddressManagerTestContext(t)
	manager := fixture.manager
	params, err := manager.NewReceiveAddress(t.Context(), "original")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := &blockingLabelStore{
		Store: manager.cfg.Store, started: make(chan struct{}),
		release: make(chan struct{}),
	}
	manager.cfg.Store = store
	done := make(chan error, 1)
	go func() {
		done <- manager.UpdateStaticAddressLabel(
			ctx, params.PkScript, "replacement",
		)
	}()
	select {
	case <-store.started:
	case <-ctx.Done():
		t.Fatal("label write did not start")
	}

	read := make(chan *AddressParameters, 1)
	go func() {
		read <- manager.GetParameters(params.PkScript)
	}()
	select {
	case snapshot := <-read:
		require.Same(t, params, snapshot)
		require.Equal(t, "original", snapshot.Label)
	case <-ctx.Done():
		t.Fatal("index read blocked on label write")
	}

	close(store.release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("label write did not finish")
	}
	require.Equal(t, "original", params.Label)
	require.Equal(t, "replacement",
		manager.GetParameters(params.PkScript).Label)
}

// TestConcurrentLabelUpdates verifies that concurrent writers leave the SQL
// record, active index and cached root on the same committed label.
func TestConcurrentLabelUpdates(t *testing.T) {
	fixture := NewAddressManagerTestContext(t)
	manager := fixture.manager
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root, err := manager.EnsureStaticAddressRoot(ctx)
	require.NoError(t, err)
	start := make(chan struct{})
	results := make(chan error, 3)
	for _, label := range []string{testTreasuryLabel, "operations", ""} {
		go func() {
			<-start
			results <- manager.UpdateStaticAddressLabel(
				ctx, root.PkScript, label,
			)
		}()
	}
	close(start)
	for range cap(results) {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("concurrent updates did not finish")
		}
	}

	stored, err := manager.GetLegacyParameters(ctx)
	require.NoError(t, err)
	active := manager.GetParameters(root.PkScript)
	cachedRoot, err := manager.EnsureStaticAddressRoot(ctx)
	require.NoError(t, err)
	require.Equal(t, stored.Label, active.Label)
	require.Same(t, active, cachedRoot)
	require.Empty(t, root.Label)
}
