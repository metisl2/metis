package keystore

import (
	"crypto"
	"crypto/rand"
	"crypto/sha3"
	"encoding/binary"
	"encoding/hex"
	"errors"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

var (
	ErrInvalidFormat        = errors.New("invalid keystore format")
	ErrUnsupportedVersion   = errors.New("unsupported keystore version")
	ErrUnsupportedAlgorithm = errors.New("unsupported algorithm")
	ErrUnsupportedKey       = errors.New("unsupported key")
	ErrInvalidKey           = errors.New("invalid key")
	ErrInvalidKDFParams     = errors.New("invalid KDF parameters")
	ErrDecrypt              = errors.New("keystore decryption failed")
)

const (
	version            = 1
	saltSize           = 32
	maxFileBytes       = 4096
	lightMemoryKiB     = 64 * 1024
	standardMemoryKiB  = 2 * 1024 * 1024
	maxMemoryPassesKiB = 6 * 1024 * 1024
)

type KeyID [32]byte

func (id KeyID) String() string { return hex.EncodeToString(id[:]) }

type KDFParams struct {
	Memory      uint32 // KiB
	Iterations  uint32
	Parallelism uint8
}

type Metadata struct {
	Version   uint32
	Algorithm Algorithm
	KeyID     KeyID
	KDF       KDFParams
}

func StandardKDFParams() KDFParams { return KDFParams{standardMemoryKiB, 1, 4} }
func LightKDFParams() KDFParams    { return KDFParams{lightMemoryKiB, 3, 4} }

func (p KDFParams) valid() bool {
	return p.Memory >= lightMemoryKiB && p.Memory <= standardMemoryKiB &&
		p.Iterations >= 1 && p.Iterations <= 10 &&
		(p.Memory == standardMemoryKiB || p.Iterations >= 3) &&
		p.Parallelism >= 1 && p.Parallelism <= 16 &&
		p.Memory%(4*uint32(p.Parallelism)) == 0 &&
		uint64(p.Memory)*uint64(p.Iterations) <= maxMemoryPassesKiB
}

func Identify(key crypto.PublicKey) (KeyID, error) {
	a, pub, err := CanonicalPublicKey(key)
	if err != nil {
		return KeyID{}, err
	}
	return keyID(a, pub), nil
}

func keyID(a Algorithm, pub []byte) KeyID {
	domain := binary.BigEndian.AppendUint16([]byte("keystore/keyid/v1"), uint16(a))
	return sha3.Sum256(append(domain, pub...))
}

func Encrypt(key crypto.Signer, password []byte, params KDFParams) ([]byte, error) {
	if params == (KDFParams{}) {
		params = StandardKDFParams()
	}
	if !params.valid() {
		return nil, ErrInvalidKDFParams
	}
	a, id, secret, err := encodePrivateKey(key)
	if err != nil {
		return nil, err
	}
	defer clear(secret)

	f := fileData{Metadata: Metadata{version, a, id, params}}
	if _, err := rand.Read(f.salt[:]); err != nil {
		return nil, err
	}
	var nonce [chacha20poly1305.NonceSizeX]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return encryptFile(f, password, nonce, secret)
}

func encryptFile(f fileData, password []byte, nonce [chacha20poly1305.NonceSizeX]byte, secret []byte) ([]byte, error) {
	key := deriveKey(password, f.salt[:], f.KDF)
	defer clear(key)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	copy(f.ciphertext[:], nonce[:])
	aead.Seal(f.ciphertext[:len(nonce)], nonce[:], secret, f.aad())
	return f.marshal()
}

func Inspect(data []byte) (Metadata, error) {
	f, err := parseFile(data)
	return f.Metadata, err
}

func Decrypt(data, password []byte) (crypto.Signer, error) {
	return decrypt(data, password, deriveKey)
}

func decrypt(data, password []byte, derive func([]byte, []byte, KDFParams) []byte) (crypto.Signer, error) {
	f, err := parseFile(data)
	if err != nil {
		return nil, err
	}
	key := derive(password, f.salt[:], f.KDF)
	defer clear(key)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	nonce := f.ciphertext[:chacha20poly1305.NonceSizeX]
	secret, err := aead.Open(nil, nonce, f.ciphertext[len(nonce):], f.aad())
	if err != nil || len(secret) != secretSize {
		clear(secret)
		return nil, ErrDecrypt
	}
	defer clear(secret)
	signer, err := decodePrivateKey(f.Algorithm, secret)
	if err != nil {
		return nil, ErrDecrypt
	}
	id, err := Identify(signer.Public())
	if err != nil || id != f.KeyID {
		return nil, ErrDecrypt
	}
	return signer, nil
}

func deriveKey(password, salt []byte, params KDFParams) []byte {
	return argon2.IDKey(password, salt, params.Iterations, params.Memory, params.Parallelism, chacha20poly1305.KeySize)
}
