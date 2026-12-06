package signer

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// LocalKey signs native messages. Coinbase is an execution address selected
// by the operator independently of the ML-DSA public key.
type LocalKey struct {
	Private  *mldsa.PrivateKey
	Coinbase common.Address
}

func (k LocalKey) PublicKey() protocol.KeyRecord {
	return protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, PublicKey: k.Private.PublicKey().Bytes()}
}
func (k LocalKey) Address() common.Address { return k.Coinbase }
func (k LocalKey) SignDigest(ctx context.Context, d common.Hash) (protocol.NativeSignature, error) {
	if err := ctx.Err(); err != nil {
		return protocol.NativeSignature{}, err
	}
	// Deterministic FIPS 204 signing makes the same reserved local request
	// reproducible after a crash between computing and persisting its response.
	raw, err := k.Private.SignDeterministic(d[:], nil)
	if err != nil {
		return protocol.NativeSignature{}, err
	}
	return protocol.NativeSignature(raw), nil
}

// SaveKey creates a new encrypted seed file. An existing key is never replaced.
func SaveKey(path, password string, key *mldsa.PrivateKey, scryptN int) error {
	if key.PublicKey().Parameters() != mldsa.MLDSA65() {
		return errors.New("expected ML-DSA-65 key")
	}
	seed := key.Bytes()
	defer clear(seed)
	encrypted, err := keystore.EncryptDataV3(seed, []byte(password), scryptN, keystore.StandardScryptP)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".native-key-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = json.NewEncoder(f).Encode(encryptedKey{protocol.MLDSA65Algorithm, encrypted})
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Link(f.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(dir) // #nosec G304 -- operator-selected key directory is synced after linking the key.
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}

type encryptedKey struct {
	Algorithm uint16
	Crypto    keystore.CryptoJSON
}

func LoadKey(path, password string, coinbase common.Address) (*LocalKey, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator-selected encrypted key file.
	if err != nil {
		return nil, err
	}
	var encrypted encryptedKey
	if err = json.Unmarshal(raw, &encrypted); err != nil {
		return nil, err
	}
	if encrypted.Algorithm != protocol.MLDSA65Algorithm {
		return nil, protocol.ErrUnsupportedSignatureAlgorithm
	}
	seed, err := keystore.DecryptDataV3(encrypted.Crypto, password)
	if err != nil {
		return nil, err
	}
	defer clear(seed)
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		return nil, err
	}
	return &LocalKey{key, coinbase}, nil
}
