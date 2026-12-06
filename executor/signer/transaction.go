// Package signer adapts digest signing to Ethereum transaction signing.
package signer

import (
	"context"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/internal/signing"
)

type Transaction struct {
	Key interface {
		signing.Backend
		KeyID() string
	}
}

func (t Transaction) KeyID() string { return t.Key.KeyID() }
func (t Transaction) SignTx(ctx context.Context, tx *types.Transaction, s types.Signer) (*types.Transaction, error) {
	sig, err := t.Key.SignDigest(ctx, signing.Secp256k1, s.Hash(tx))
	if err != nil {
		return nil, err
	}
	return tx.WithSignature(s, sig)
}
