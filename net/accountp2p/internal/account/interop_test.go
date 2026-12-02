package account

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"testing"
	"time"

	"github.com/anyproto/any-sync/util/crypto"
	"github.com/stretchr/testify/require"
	"github.com/tmc/go-iroh/pkarr"
)

// Both committed relay payloads were decoded by the v0.8.3 SDK and Heart.
// This fixed identity is used only for the interop vectors.
func TestSignedRecordInterop(t *testing.T) {
	identity := crypto.NewEd25519PrivKey(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x42}, ed25519.SeedSize)))
	sign, enc, err := crypto.DeriveDiscoveryKeys(identity)
	require.NoError(t, err)
	keys, err := NewKeys(sign, enc)
	require.NoError(t, err)
	dev := Device{PeerId: identity.GetPublic().PeerId(), Relay: "https://relay.example/", LastSeen: time.Unix(1740000000, 0).UTC()}
	for _, name := range []string{"sdk-v0.8.3", "heart"} {
		raw, err := os.ReadFile("testdata/" + name + ".pkarr")
		require.NoError(t, err)
		signed, err := pkarr.FromRelayPayload(keys.Public(), raw)
		require.NoError(t, err)
		rec, err := Open(keys, signed)
		require.NoError(t, err)
		require.Equal(t, Record{Version: RecordVersion, Devices: []Device{dev}}, rec)
	}
}
