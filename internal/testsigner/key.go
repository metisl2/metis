// Package testsigner supplies reproducible test-only role keys from fixture seeds.
package testsigner

import (
	"context"
	"crypto/ecdsa"
	"crypto/mldsa"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
)

// Profile is the default development profile used by isolated signer tests.
var Profile = common.HexToHash("0x8f3052043db1d1c75777c570449e88d7ec751c2a57aac003976857d612749613")

type Key struct{ Private *ecdsa.PrivateKey }

func (k Key) native() *mldsa.PrivateKey {
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), crypto.FromECDSA(k.Private))
	if err != nil {
		panic(err)
	}
	return key
}
func (k Key) Address() common.Address { return crypto.PubkeyToAddress(k.Private.PublicKey) }
func (k Key) PublicKey() protocol.KeyRecord {
	return protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, PublicKey: k.native().PublicKey().Bytes()}
}
func (k Key) Backend() *signing.LocalKey {
	local, err := signing.NewLocalKey(k.native())
	if err != nil {
		panic(err)
	}
	return local
}
func (k Key) SignDigest(ctx context.Context, d common.Hash) (protocol.NativeSignature, error) {
	return k.Backend().SignDigest(ctx, signing.MLDSA65, d)
}

func Open(dir string, key *ecdsa.PrivateKey, source signer.FinalizedSource) (*signer.Signer, error) {
	fixture := Key{key}
	return signer.Open(dir, fixture.Backend(), fixture.PublicKey(), fixture.Address(), source)
}

// Sign returns the encoded native signature for fixtures that submit raw PoP
// or intentionally re-sign a changed stage object.
func Sign(d []byte, key *ecdsa.PrivateKey) ([]byte, error) {
	return (Key{key}).native().SignDeterministic(d, nil)
}
func PublicKey(key *ecdsa.PrivateKey) []byte {
	return Key{key}.PublicKey().PublicKey
}
