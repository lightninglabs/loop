package tapsdk

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/lightninglabs/loop/swapkit"
	sdk "github.com/lightninglabs/tap-sdk"
	"github.com/lightninglabs/taproot-assets/tappsbt"
	"github.com/stretchr/testify/require"
)

// uncheckedPackage encodes changed without the SDK's validating marshaler,
// reusing the envelope header of the valid package.
func uncheckedPackage(t *testing.T,
	valid, changed *sdk.CustomAnchorTransferPackage) []byte {

	t.Helper()
	raw, err := valid.MarshalBinary()
	require.NoError(t, err)
	type packageJSON sdk.CustomAnchorTransferPackage
	// Preserve the existing SDK/contract JSON field names.
	//nolint:musttag
	payload, err := json.Marshal((*packageJSON)(changed))
	require.NoError(t, err)
	headerSize := bytes.IndexByte(raw, '{')
	require.Positive(t, headerSize)
	raw = append(raw[:headerSize:headerSize], payload...)
	binary.BigEndian.PutUint32(raw[headerSize-4:headerSize],
		uint32(len(payload)))
	return raw
}

func TestDecodePackage(t *testing.T) {
	approved, final := nativeSignedFixture(t)
	for _, pkg := range []*sdk.CustomAnchorTransferPackage{approved, final} {
		raw, err := pkg.MarshalBinary()
		require.NoError(t, err)
		decoded, err := DecodePackage(raw)
		require.NoError(t, err)
		require.Equal(t, pkg.PackageDigest, decoded.PackageDigest)
		require.Equal(t, pkg.CommittedPackageDigest,
			decoded.CommittedPackageDigest)
	}

	changed := approved.Clone()
	changed.Outputs[0].Amount++
	raw := uncheckedPackage(t, approved, changed)
	decoded, err := DecodePackage(raw)
	require.Error(t, err)
	require.Nil(t, decoded)

	_, err = DecodePackage(raw[:len(raw)-1])
	require.Error(t, err)
	_, err = DecodePackage(nil)
	require.Error(t, err)
}

func TestDecodePackageSizeLimit(t *testing.T) {
	_, err := DecodePackage(make([]byte, MaxPackageBytes+1))
	require.ErrorIs(t, err, swapkit.ErrInvalid)
}

// TestVirtualPacketVersions checks the temporary decoder guard against
// the version field in a real SDK packet, directly and through the
// package decoder.
func TestVirtualPacketVersions(t *testing.T) {
	pkg := signingPackage(t)
	require.NotEmpty(t, pkg.ActiveVirtualPsbts)
	require.True(t, validPacketVersions(pkg.ActiveVirtualPsbts))
	_, err := DecodePackage(uncheckedPackage(t, pkg, pkg))
	require.NoError(t, err)

	packet, err := DecodePSBT(pkg.ActiveVirtualPsbts[0])
	require.NoError(t, err)
	for _, field := range packet.Unknowns {
		if !bytes.Equal(field.Key, tappsbt.PsbtKeyTypeGlobalTapPsbtVersion) {
			continue
		}

		for _, value := range [][]byte{nil, {0, 0}} {
			field.Value = value
			raw, err := EncodePSBT(packet)
			require.NoError(t, err)
			require.False(t, validPacketVersions([][]byte{raw}))

			// The package decoder must reject the packet in
			// either role before the SDK decodes it.
			active, passive := pkg.Clone(), pkg.Clone()
			active.ActiveVirtualPsbts[0] = raw
			passive.PassiveVirtualPsbts = [][]byte{raw}
			for _, changed := range []*sdk.CustomAnchorTransferPackage{
				active, passive,
			} {
				_, err := DecodePackage(
					uncheckedPackage(t, pkg, changed),
				)
				require.ErrorIs(t, err, swapkit.ErrInvalid)
			}
		}
		return
	}
	t.Fatal("fixture is missing a virtual packet version")
}
