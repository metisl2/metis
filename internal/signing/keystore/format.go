package keystore

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	aadDomain      = "keystore"
	aadSize        = 87
	ciphertextSize = chacha20poly1305.NonceSizeX + secretSize + chacha20poly1305.Overhead
)

// Pointers distinguish a missing or null field from a valid zero value.
type jsonFile struct {
	Version    *uint32  `json:"version"`
	Algorithm  *string  `json:"algorithm"`
	KeyID      *string  `json:"keyid"`
	KDF        *jsonKDF `json:"kdf"`
	Ciphertext *string  `json:"ciphertext"`
}

type jsonKDF struct {
	Memory      *uint32 `json:"memory"`
	Iterations  *uint32 `json:"iterations"`
	Parallelism *uint8  `json:"parallelism"`
	Salt        *string `json:"salt"`
}

type fileData struct {
	Metadata
	salt       [saltSize]byte
	ciphertext [ciphertextSize]byte
}

func parseFile(data []byte) (fileData, error) {
	if len(data) > maxFileBytes {
		return fileData{}, ErrInvalidFormat
	}
	var raw jsonFile
	if err := json.Unmarshal(data, &raw, json.RejectUnknownMembers(true)); err != nil {
		return fileData{}, ErrInvalidFormat
	}
	if raw.Version == nil || raw.Algorithm == nil || raw.KeyID == nil || raw.KDF == nil || raw.Ciphertext == nil ||
		raw.KDF.Memory == nil || raw.KDF.Iterations == nil || raw.KDF.Parallelism == nil || raw.KDF.Salt == nil {
		return fileData{}, ErrInvalidFormat
	}
	if *raw.Version != version {
		return fileData{}, ErrUnsupportedVersion
	}
	a, err := ParseAlgorithm(*raw.Algorithm)
	if err != nil {
		return fileData{}, err
	}
	var f fileData
	f.Version, f.Algorithm = version, a
	f.KDF = KDFParams{*raw.KDF.Memory, *raw.KDF.Iterations, *raw.KDF.Parallelism}
	if !decodeHex(f.KeyID[:], *raw.KeyID) || !decodeHex(f.salt[:], *raw.KDF.Salt) || !decodeHex(f.ciphertext[:], *raw.Ciphertext) {
		return fileData{}, ErrInvalidFormat
	}
	if !f.KDF.valid() {
		return fileData{}, ErrInvalidKDFParams
	}
	return f, nil
}

func decodeHex(dst []byte, value string) bool {
	if len(value) != hex.EncodedLen(len(dst)) {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	_, err := hex.Decode(dst, []byte(value))
	return err == nil
}

func (f fileData) aad() []byte {
	aad := make([]byte, 0, aadSize)
	aad = append(aad, aadDomain...)
	aad = binary.BigEndian.AppendUint32(aad, f.Version)
	aad = binary.BigEndian.AppendUint16(aad, uint16(f.Algorithm))
	aad = append(aad, f.KeyID[:]...)
	aad = binary.BigEndian.AppendUint32(aad, f.KDF.Memory)
	aad = binary.BigEndian.AppendUint32(aad, f.KDF.Iterations)
	aad = append(aad, f.KDF.Parallelism)
	return append(aad, f.salt[:]...)
}

func (f fileData) marshal() ([]byte, error) {
	algorithm, id := f.Algorithm.String(), f.KeyID.String()
	salt, ciphertext := hex.EncodeToString(f.salt[:]), hex.EncodeToString(f.ciphertext[:])
	kdf := jsonKDF{&f.KDF.Memory, &f.KDF.Iterations, &f.KDF.Parallelism, &salt}
	return json.Marshal(jsonFile{&f.Version, &algorithm, &id, &kdf, &ciphertext})
}
