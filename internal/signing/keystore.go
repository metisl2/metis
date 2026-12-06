// Package signing supplies local and remote digest signing backends.
package signing

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/mldsa"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/signing/keystore"
)

type Algorithm = keystore.Algorithm

const (
	Secp256k1 = keystore.Secp256k1
	MLDSA44   = keystore.MLDSA44
	MLDSA65   = keystore.MLDSA65
	MLDSA87   = keystore.MLDSA87
)

var ErrUnsupportedAlgorithm = keystore.ErrUnsupportedAlgorithm

// ErrSigningRefused indicates that the request was rejected before signing.
var ErrSigningRefused = errors.New("signing service refused the request")

type Backend interface {
	SupportedAlgorithms() []Algorithm
	SignDigest(context.Context, Algorithm, common.Hash) ([]byte, error)
}

type digestSigner func(context.Context, common.Hash) ([]byte, error)
type algorithms map[Algorithm]digestSigner

func (a algorithms) supported() []Algorithm { return slices.Sorted(maps.Keys(a)) }

func (a algorithms) sign(ctx context.Context, algorithm Algorithm, digest common.Hash) ([]byte, error) {
	sign := a[algorithm]
	if sign == nil {
		return nil, fmt.Errorf("%w: ID %d", ErrUnsupportedAlgorithm, algorithm)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return sign(ctx, digest)
}

type LocalKey struct {
	algorithms algorithms
	publicKey  []byte
	keyID      string
	address    common.Address
}

func NewLocalKey(key crypto.Signer) (*LocalKey, error) {
	var pub crypto.PublicKey
	var sign digestSigner
	switch k := key.(type) {
	case *ecdsa.PrivateKey:
		if k == nil {
			return nil, keystore.ErrInvalidKey
		}
		pub = &k.PublicKey
		sign = func(_ context.Context, d common.Hash) ([]byte, error) {
			return ethcrypto.Sign(d[:], k)
		}
	case *mldsa.PrivateKey:
		if k == nil || *k == (mldsa.PrivateKey{}) {
			return nil, keystore.ErrInvalidKey
		}
		pub = k.PublicKey()
		// The reserved request can be reproduced after interruption before release.
		sign = func(_ context.Context, d common.Hash) ([]byte, error) {
			return k.SignDeterministic(d[:], nil)
		}
	default:
		return nil, keystore.ErrUnsupportedKey
	}
	algorithm, canonical, err := keystore.CanonicalPublicKey(pub)
	if err != nil {
		return nil, err
	}
	local := &LocalKey{publicKey: canonical, algorithms: algorithms{algorithm: sign}}
	if ethereum, ok := pub.(*ecdsa.PublicKey); ok {
		local.address = ethcrypto.PubkeyToAddress(*ethereum)
		local.keyID = KeystoreID(local.address)
	}
	return local, nil
}

func (k *LocalKey) SupportedAlgorithms() []Algorithm { return k.algorithms.supported() }
func (k *LocalKey) SignDigest(ctx context.Context, algorithm Algorithm, digest common.Hash) ([]byte, error) {
	return k.algorithms.sign(ctx, algorithm, digest)
}
func (k *LocalKey) PublicKey() []byte   { return bytes.Clone(k.publicKey) }
func (k *LocalKey) Deterministic() bool { return true }
func (k *LocalKey) KeyID() string       { return k.keyID }

func KeystoreID(address common.Address) string { return "keystore:" + address.Hex() }

// ReadPasswordFile removes line terminators while preserving passphrase bytes.
func ReadPasswordFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- operator-configured password file.
	if err != nil {
		clear(data)
		return nil, err
	}
	password := bytes.TrimRight(data, "\r\n")
	if len(password) == 0 {
		return nil, errors.New("empty key password")
	}
	return password, nil
}

func LoadLocalKey(path, passwordFile string) (*LocalKey, error) {
	password, err := ReadPasswordFile(passwordFile)
	if err != nil {
		return nil, err
	}
	defer clear(password)
	key, err := keystore.Load(path, password)
	if err != nil {
		return nil, err
	}
	return NewLocalKey(key)
}

func OpenKeystore(path, passwordFile string, address common.Address) (*LocalKey, error) {
	key, err := LoadLocalKey(path, passwordFile)
	if err != nil {
		return nil, err
	}
	if key.algorithms[Secp256k1] == nil {
		return nil, fmt.Errorf("%w: Ethereum transaction requires secp256k1", ErrUnsupportedAlgorithm)
	}
	if key.address != address {
		return nil, errors.New("keystore public key does not match configured sender")
	}
	return key, nil
}

// Key is a signing backend with a bound canonical public key and a response
// reproducibility guarantee for a repeated request.
type Key interface {
	Backend
	PublicKey() []byte
	Deterministic() bool
}

func OpenNativeKey(ctx context.Context, path, passwordFile, keyARN string) (Key, error) {
	if keyARN != "" && path == "" && passwordFile == "" {
		return OpenNativeKMS(ctx, keyARN)
	}
	if keyARN == "" && path != "" && passwordFile != "" {
		return LoadLocalKey(path, passwordFile)
	}
	return nil, errors.New("expected either key file and password file or KMS key ARN")
}
