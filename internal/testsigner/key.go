// Package testsigner supplies reproducible test-only role keys from fixture seeds.
package testsigner

import (
	"context"
	"crypto/ecdsa"
	"crypto/mldsa"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
)

// Profile is the default development profile used by isolated signer tests.
var Profile = common.HexToHash("0x8f3052043db1d1c75777c570449e88d7ec751c2a57aac003976857d612749613")

type Key struct{ Private *ecdsa.PrivateKey }

func (k Key) local() signer.LocalKey {
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), crypto.FromECDSA(k.Private))
	if err != nil {
		panic(err)
	}
	return signer.LocalKey{Private: key, Coinbase: k.Address()}
}
func (k Key) Address() common.Address       { return crypto.PubkeyToAddress(k.Private.PublicKey) }
func (k Key) PublicKey() protocol.KeyRecord { return k.local().PublicKey() }
func (k Key) SignDigest(ctx context.Context, d common.Hash) (protocol.NativeSignature, error) {
	return k.local().SignDigest(ctx, d)
}

func Open(dir string, key *ecdsa.PrivateKey, source signer.FinalizedSource) (*signer.Signer, error) {
	local := Key{key}.local()
	return signer.Open(dir, local, local.PublicKey(), source)
}

// Sign returns the encoded native signature for fixtures that submit raw PoP
// or intentionally re-sign a changed stage object.
func Sign(d []byte, key *ecdsa.PrivateKey) ([]byte, error) {
	local := Key{key}.local()
	return local.Private.SignDeterministic(d, nil)
}
func PublicKey(key *ecdsa.PrivateKey) []byte {
	return Key{key}.PublicKey().PublicKey
}
