package deposit

import (
	"context"
	"database/sql"
	"math"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/jackc/pgx/v5"
	"github.com/lightninglabs/loop/fsm"
	"github.com/lightninglabs/loop/loopdb"
	"github.com/lightninglabs/loop/loopdb/sqlc"
	"github.com/lightninglabs/loop/staticaddr/address"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightninglabs/loop/staticaddr/version"
	"github.com/lightninglabs/loop/test"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

func TestCreateDepositRejectsUnpersistedAddress(t *testing.T) {
	store := NewSqlStore(nil)
	deposit := &Deposit{
		AddressParams: &script.Parameters{},
	}

	err := store.CreateDeposit(context.Background(), deposit)
	require.ErrorContains(t, err, "static address ID must be set")
}

func TestCreateDepositRejectsMissingAddress(t *testing.T) {
	store := NewSqlStore(nil)
	err := store.CreateDeposit(context.Background(), &Deposit{})
	require.ErrorContains(t, err, "static address parameters must be set")
}

// TestDepositAddressOwnershipRoundTrip asserts that every deposit read path
// restores the static address parameters referenced by the deposit row.
func TestDepositAddressOwnershipRoundTrip(t *testing.T) {
	ctx := context.Background()
	testDB := loopdb.NewTestDB(t)
	defer testDB.Close()

	addressStore := address.NewSqlStore(testDB.BaseDB)
	_, clientPubkey := test.CreateKey(1)
	_, serverPubkey := test.CreateKey(2)
	addressParams := &script.Parameters{
		ClientPubkey: clientPubkey,
		ServerPubkey: serverPubkey,
		Expiry:       144,
		KeyLocator: keychain.KeyLocator{
			Family: 123,
			Index:  456,
		},
		PkScript:         []byte{0x51, 0x20, 0x01},
		ProtocolVersion:  version.ProtocolVersion_V0,
		InitiationHeight: 789,
		Label:            "treasury",
	}

	err := addressStore.CreateStaticAddress(ctx, addressParams)
	require.NoError(t, err)
	addressParams.ID, err = addressStore.GetStaticAddressID(
		ctx, addressParams.PkScript,
	)
	require.NoError(t, err)

	depositID, err := GetRandomDepositID()
	require.NoError(t, err)

	deposit := &Deposit{
		ID:                   depositID,
		Hash:                 wire.NewMsgTx(2).TxHash(),
		Index:                3,
		Value:                100_000,
		ConfirmationHeight:   321,
		TimeOutSweepPkScript: []byte{0x00, 0x14, 0x02},
		AddressParams:        addressParams,
		state:                Deposited,
	}

	store := NewSqlStore(testDB.BaseDB)
	require.NoError(t, store.CreateDeposit(ctx, deposit))

	assertOwnership := func(t *testing.T, restored *Deposit) {
		t.Helper()
		require.NotNil(t, restored.AddressParams)
		require.Equal(t, addressParams.ID, restored.AddressParams.ID)
		require.Equal(
			t, addressParams.ClientPubkey.SerializeCompressed(),
			restored.AddressParams.ClientPubkey.SerializeCompressed(),
		)
		require.Equal(
			t, addressParams.ServerPubkey.SerializeCompressed(),
			restored.AddressParams.ServerPubkey.SerializeCompressed(),
		)
		require.Equal(t, addressParams.Expiry,
			restored.AddressParams.Expiry)
		require.Equal(t, addressParams.KeyLocator,
			restored.AddressParams.KeyLocator)
		require.Equal(t, addressParams.PkScript,
			restored.AddressParams.PkScript)
		require.Equal(t, addressParams.ProtocolVersion,
			restored.AddressParams.ProtocolVersion)
		require.Equal(t, addressParams.InitiationHeight,
			restored.AddressParams.InitiationHeight)
		require.Equal(t, addressParams.Label,
			restored.AddressParams.Label)
	}

	restored, err := store.GetDeposit(ctx, depositID)
	require.NoError(t, err)
	assertOwnership(t, restored)

	restored, err = store.DepositForOutpoint(ctx, deposit.OutPoint.String())
	require.NoError(t, err)
	assertOwnership(t, restored)

	allDeposits, err := store.AllDeposits(ctx)
	require.NoError(t, err)
	require.Len(t, allDeposits, 1)
	assertOwnership(t, allDeposits[0])
}

func TestAddressDepositsInvalidPage(t *testing.T) {
	store := NewSqlStore(nil)
	for _, page := range []struct{ after, limit int32 }{
		{-1, 1}, {0, 0}, {0, -1}, {0, math.MaxInt32},
	} {
		_, _, err := store.AddressDeposits(
			t.Context(), nil, page.after, page.limit, false,
		)
		require.ErrorContains(t, err, "invalid static address page")
	}
}

// TestAddressDepositsPage verifies that only deposits on requested addresses
// are loaded. A deposit on the second address has no state history.
func TestAddressDepositsPage(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	db := loopdb.NewTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store := NewSqlStore(db.BaseDB)
	first := newStoredDeposit(t, store, 1)
	second := newStoredDeposit(t, store, 2)

	addrStore := address.NewSqlStore(db.BaseDB)
	next := *first.AddressParams
	next.PkScript = []byte{0x51, 0x20, 0x02}
	next.KeyLocator.Index++
	next.Label = "ops, backup"
	require.NoError(t, addrStore.CreateStaticAddress(ctx, &next))
	var err error
	next.ID, err = addrStore.GetStaticAddressID(ctx, next.PkScript)
	require.NoError(t, err)

	id, err := GetRandomDepositID()
	require.NoError(t, err)
	broken := &Deposit{
		ID:                   id,
		Hash:                 first.Hash,
		Index:                first.Index + 1,
		TimeOutSweepPkScript: next.PkScript,
		AddressParams:        &next,
	}
	require.NoError(t, store.CreateDeposit(ctx, broken))
	_, err = db.DB.ExecContext(ctx,
		"DELETE FROM deposit_updates WHERE deposit_id = $1", id[:])
	require.NoError(t, err)

	labels := []string{"ops, backup", "", ""}
	groups, cursor, err := store.AddressDeposits(ctx, labels, 0, 1, true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, first.AddressParams.ID, cursor)
	require.Len(t, groups[0].Deposits, 2)
	require.Equal(t, first.ID, groups[0].Deposits[0].ID)
	require.Equal(t, second.ID, groups[0].Deposits[1].ID)

	groups, end, err := store.AddressDeposits(ctx, labels, cursor, 1, false)
	require.NoError(t, err)
	require.Zero(t, end)
	require.Len(t, groups, 1)
	require.Equal(t, next.ID, groups[0].Address.ID)
	require.Empty(t, groups[0].Deposits)

	_, _, err = store.AddressDeposits(ctx, labels, cursor, 1, true)
	require.ErrorContains(t, err, "missing state")
}

func TestToDeposit(t *testing.T) {
	depositID, err := GetRandomDepositID()
	require.NoError(t, err)

	swapHash, err := lntypes.MakeHash(dummyHashBytes())
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	txHash := tx.TxHash()
	_, clientPubkey := test.CreateKey(3)
	_, serverPubkey := test.CreateKey(4)

	validRow := sqlc.AllDepositsRow{
		DepositID:          depositID[:],
		TxHash:             txHash[:],
		Amount:             100000000,
		ConfirmationHeight: 123456,
		StaticAddressID: sql.NullInt32{
			Int32: 1,
			Valid: true,
		},
		ClientPubkey: clientPubkey.SerializeCompressed(),
		ServerPubkey: serverPubkey.SerializeCompressed(),
		Expiry: sql.NullInt32{
			Int32: 144,
			Valid: true,
		},
		ClientKeyFamily: sql.NullInt32{
			Int32: 123,
			Valid: true,
		},
		ClientKeyIndex: sql.NullInt32{
			Int32: 456,
			Valid: true,
		},
		Pkscript: []byte{0x51, 0x20, 0x01},
		ProtocolVersion: sql.NullInt32{
			Valid: true,
		},
		InitiationHeight: sql.NullInt32{
			Int32: 789,
			Valid: true,
		},
	}
	validRowWithSwap := validRow
	validRowWithSwap.SwapHash = swapHash[:]
	rowWithoutAddress := validRow
	rowWithoutAddress.StaticAddressID = sql.NullInt32{}

	tests := []struct {
		name       string
		row        sqlc.AllDepositsRow
		lastUpdate sqlc.DepositUpdate
		expectErr  bool
	}{
		{
			name: "valid data with swap",
			row:  validRowWithSwap,
			lastUpdate: sqlc.DepositUpdate{
				UpdateState: "completed",
			},
			expectErr: false,
		},
		{
			name: "valid data without swap",
			row:  validRow,
			lastUpdate: sqlc.DepositUpdate{
				UpdateState: "completed",
			},
			expectErr: false,
		},
		{
			name: "missing static address ownership",
			row:  rowWithoutAddress,
			lastUpdate: sqlc.DepositUpdate{
				UpdateState: "completed",
			},
			expectErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := ToDeposit(test.row, test.lastUpdate)
			if test.expectErr {
				require.Error(t, err)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, fsm.StateType(test.lastUpdate.UpdateState), result.state)
			}
		})
	}
}

func dummyHashBytes() []byte {
	return []byte{0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b,
		0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15,
		0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
		0x20, 0x21, 0x22, 0x23}
}

// TestErrNoRows ensures that pgx.ErrNoRows is a wrapped sql.ErrNoRows, so we
// don't have to check against both of them.
func TestErrNoRows(t *testing.T) {
	require.ErrorIs(t, pgx.ErrNoRows, sql.ErrNoRows)
}
