// Package keystore reads and writes single-key Metis Keystore V1 files.
package keystore

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/mldsa"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"
)

type Algorithm uint16

const (
	Secp256k1 Algorithm = 1
	MLDSA44   Algorithm = 2
	MLDSA65   Algorithm = 3
	MLDSA87   Algorithm = 4
)

const secretSize = 32

var algorithms = [...]struct {
	name   string
	params mldsa.Parameters
}{
	Secp256k1: {name: "secp256k1"},
	MLDSA44:   {"ml-dsa-44", mldsa.MLDSA44()},
	MLDSA65:   {"ml-dsa-65", mldsa.MLDSA65()},
	MLDSA87:   {"ml-dsa-87", mldsa.MLDSA87()},
}

func (a Algorithm) String() string {
	if a == 0 || int(a) >= len(algorithms) {
		return ""
	}
	return algorithms[a].name
}

func ParseAlgorithm(name string) (Algorithm, error) {
	for i := int(Secp256k1); i < len(algorithms); i++ {
		if algorithms[i].name == name {
			return Algorithm(i), nil
		}
	}
	return 0, ErrUnsupportedAlgorithm
}

func GenerateKey(a Algorithm) (crypto.Signer, error) {
	if a.String() == "" {
		return nil, ErrUnsupportedAlgorithm
	}
	if a == Secp256k1 {
		return ethcrypto.GenerateKey()
	}
	return mldsa.GenerateKey(algorithms[a].params)
}

// CanonicalPublicKey identifies the algorithm and returns its public key encoding.
func CanonicalPublicKey(key crypto.PublicKey) (Algorithm, []byte, error) {
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		curve := ethcrypto.S256()
		//nolint:staticcheck // The standard ECDSA encoding APIs support only NIST curves.
		if k == nil || k.Curve == nil || k.X == nil || k.Y == nil {
			return 0, nil, ErrInvalidKey
		}
		if k.Curve != curve {
			return 0, nil, ErrUnsupportedKey
		}
		//nolint:staticcheck // Reject malformed coordinates before geth SEC1 encoding.
		if k.X.Sign() < 0 || k.Y.Sign() < 0 || k.X.Cmp(curve.Params().P) >= 0 || k.Y.Cmp(curve.Params().P) >= 0 || !curve.IsOnCurve(k.X, k.Y) {
			return 0, nil, ErrInvalidKey
		}
		return Secp256k1, ethcrypto.CompressPubkey(k), nil
	case *mldsa.PublicKey:
		if k == nil || *k == (mldsa.PublicKey{}) {
			return 0, nil, ErrInvalidKey
		}
		params := k.Parameters()
		for i := MLDSA44; i <= MLDSA87; i++ {
			if params == algorithms[i].params {
				return i, k.Bytes(), nil
			}
		}
		return 0, nil, ErrUnsupportedKey
	case nil:
		return 0, nil, ErrInvalidKey
	default:
		return 0, nil, ErrUnsupportedKey
	}
}

func encodePrivateKey(key crypto.Signer) (Algorithm, KeyID, []byte, error) {
	switch k := key.(type) {
	case *ecdsa.PrivateKey:
		//nolint:staticcheck // The standard ECDSA encoding APIs cannot encode a secp256k1 scalar.
		if k == nil || k.D == nil || k.D.Sign() <= 0 || k.D.Cmp(ethcrypto.S256().Params().N) >= 0 {
			return 0, KeyID{}, nil, ErrInvalidKey
		}
		a, pub, err := CanonicalPublicKey(&k.PublicKey)
		if err != nil {
			return 0, KeyID{}, nil, err
		}
		secret := ethcrypto.FromECDSA(k)
		x, y := ethcrypto.S256().ScalarBaseMult(secret)
		if x.Cmp(k.X) != 0 || y.Cmp(k.Y) != 0 {
			clear(secret)
			return 0, KeyID{}, nil, ErrInvalidKey
		}
		return a, keyID(a, pub), secret, nil
	case *mldsa.PrivateKey:
		if k == nil || *k == (mldsa.PrivateKey{}) {
			return 0, KeyID{}, nil, ErrInvalidKey
		}
		a, pub, err := CanonicalPublicKey(k.PublicKey())
		if err != nil {
			return 0, KeyID{}, nil, err
		}
		return a, keyID(a, pub), k.Bytes(), nil
	case nil:
		return 0, KeyID{}, nil, ErrInvalidKey
	default:
		return 0, KeyID{}, nil, ErrUnsupportedKey
	}
}

func decodePrivateKey(a Algorithm, secret []byte) (crypto.Signer, error) {
	if a == Secp256k1 {
		return ethcrypto.ToECDSA(secret)
	}
	return mldsa.NewPrivateKey(algorithms[a].params, secret)
}
