package deposit

import (
	"context"

	btcaddr "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightninglabs/lndclient"
	"github.com/lightninglabs/loop/staticaddr/script"
	"github.com/lightningnetwork/lnd/lnwallet"
)

// LightningClient exposes the lnd chain information required to reconcile
// wallet confirmation counts against an authoritative height.
type LightningClient interface {
	GetInfo(ctx context.Context) (*lndclient.Info, error)
}

const (
	IdLength = 32
)

// AddressDeposits holds a matching address even when it has no deposits.
type AddressDeposits struct {
	Address  *script.Parameters
	Deposits []*Deposit
}

// Store is the database interface that is used to store and retrieve
// static address deposits.
type Store interface {
	// CreateDeposit inserts a new deposit into the store.
	CreateDeposit(ctx context.Context, deposit *Deposit) error

	// UpdateDeposit updates the deposit in the database.
	UpdateDeposit(ctx context.Context, deposit *Deposit) error

	// GetDeposit retrieves a deposit with depositID from the database.
	GetDeposit(ctx context.Context, depositID ID) (*Deposit, error)

	// DepositForOutpoint retrieves the deposit with the given outpoint.
	DepositForOutpoint(ctx context.Context, outpoint string) (*Deposit,
		error)

	// AllDeposits retrieves all deposits from the store.
	AllDeposits(ctx context.Context) ([]*Deposit, error)

	// AddressDeposits returns a page of addresses matching any exact label.
	// An empty label list selects every address. The next cursor is zero
	// when there are no further matching addresses.
	AddressDeposits(ctx context.Context, labels []string, afterID,
		limit int32, includeDeposits bool) ([]AddressDeposits, int32,
		error)

	// SetOnchainCosts stores the on-chain cost of the given deposits. A
	// deposit whose cost has already been determined keeps it.
	SetOnchainCosts(ctx context.Context, costs map[ID]OnchainCost) error
}

// AddressManager handles fetching of address parameters.
type AddressManager interface {
	// GetStaticAddressParameters returns the static address parameters.
	GetStaticAddressParameters(ctx context.Context) (*script.Parameters,
		error)

	// GetParameters returns active static address parameters for the given
	// pkScript.
	GetParameters(pkScript []byte) *script.Parameters

	// GetStaticAddress returns the deposit address for the given
	// client and server public keys.
	GetStaticAddress(ctx context.Context) (*script.StaticAddress, error)

	// ListUnspent returns a list of utxos at the static address.
	ListUnspent(ctx context.Context, minConfs,
		maxConfs int32) ([]*lnwallet.Utxo, error)

	// GetTaprootAddress returns a taproot address.
	GetTaprootAddress(clientPubkey, serverPubkey *btcec.PublicKey,
		expiry int64) (*btcaddr.AddressTaproot, error)
}
