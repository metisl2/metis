package signing

import (
	"context"
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/txmanager"
)

func (k *LocalKey) Address() common.Address { return k.address }
func (k *KMS) Address() common.Address      { return k.address }

type Transaction struct {
	Key interface {
		Backend
		KeyID() string
		Address() common.Address
	}
}

func (t Transaction) Address() common.Address { return t.Key.Address() }
func (t Transaction) KeyID() string           { return t.Key.KeyID() }
func (t Transaction) SignTransaction(ctx context.Context, r txmanager.SigningRequest) (*types.Transaction, error) {
	tx := r.Unsigned
	if tx == nil || r.KeyID != t.KeyID() || r.Domain.Sender != t.Address() || r.Domain.Genesis == (common.Hash{}) || r.IntentID == (common.Hash{}) || r.Version == 0 || r.Domain.ChainID == nil || tx.ChainId().Cmp(r.Domain.ChainID) != 0 || tx.Nonce() != r.Nonce || (tx.Type() != types.DynamicFeeTxType && tx.Type() != types.BlobTxType) {
		return nil, errors.New("invalid signing request identity")
	}
	signer := types.LatestSignerForChainID(r.Domain.ChainID)
	v, s, u := tx.RawSignatureValues()
	if v.Sign() != 0 || s.Sign() != 0 || u.Sign() != 0 || signer.Hash(tx) != r.Digest {
		return nil, errors.New("invalid unsigned transaction digest")
	}
	sig, err := t.Key.SignDigest(ctx, Secp256k1, r.Digest)
	if err != nil {
		return nil, err
	}
	signed, err := tx.WithSignature(signer, sig)
	if err != nil {
		return nil, err
	}
	if sender, err := types.Sender(signer, signed); err != nil || sender != r.Domain.Sender {
		return nil, errors.New("wrong signing address")
	}
	return signed, nil
}

// WorkingKey opens credentials only when a new signature is required.
type WorkingKey struct {
	Sender                                common.Address
	KeystoreFile, PasswordFile, KMSKeyARN string
}

func (k WorkingKey) Address() common.Address { return k.Sender }
func (k WorkingKey) KeyID() string {
	if k.KMSKeyARN != "" {
		return k.KMSKeyARN
	}
	return KeystoreID(k.Sender)
}

func (k WorkingKey) Validate() error {
	if k.KMSKeyARN != "" {
		id, e := arn.Parse(k.KMSKeyARN)
		if e != nil || id.Service != "kms" || id.Region == "" || id.AccountID == "" || !strings.HasPrefix(id.Resource, "key/") || id.Resource == "key/" {
			return errors.New("KMSKeyARN must identify a fixed regional key")
		}
	}
	if k.Sender == (common.Address{}) || (k.KMSKeyARN != "" && (k.KeystoreFile != "" || k.PasswordFile != "")) || (k.KMSKeyARN == "" && (k.KeystoreFile == "" || k.PasswordFile == "")) {
		return errors.New("choose one complete working account backend")
	}
	return nil
}

// OpenSigner verifies the configured identity without dispatching a signature.
// The coordinator uses this signer only for the current attempt.
func (k WorkingKey) OpenSigner(ctx context.Context) (txmanager.Backend, error) {
	if err := k.Validate(); err != nil {
		return nil, err
	}
	var t Transaction
	var err error
	if k.KMSKeyARN != "" {
		t.Key, err = OpenKMS(ctx, k.KMSKeyARN, k.Sender)
	} else {
		t.Key, err = OpenKeystore(k.KeystoreFile, k.PasswordFile, k.Sender)
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (k WorkingKey) SignTransaction(ctx context.Context, r txmanager.SigningRequest) (*types.Transaction, error) {
	t, err := k.OpenSigner(ctx)
	if err != nil {
		return nil, err
	}
	return t.SignTransaction(ctx, r)
}
