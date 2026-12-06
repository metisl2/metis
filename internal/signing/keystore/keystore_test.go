package keystore

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

type vector struct {
	Algorithm, Secret, PublicKey, KeyID, Password, Salt, Nonce, DerivedKey, AAD, Ciphertext string
	KDF                                                                                     KDFParams
	Keystore                                                                                json.RawMessage
}

func vectors(t testing.TB) []vector {
	t.Helper()
	raw, err := os.ReadFile("../../../spec/testvectors/keystore-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var all []vector
	if err := json.Unmarshal(raw, &all); err != nil || len(all) != 4 {
		t.Fatalf("expected four fixture algorithms: %v", err)
	}
	return all
}

func unhex(t testing.TB, value string) []byte {
	t.Helper()
	out, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestKeystoreVectors(t *testing.T) {
	for _, v := range vectors(t) {
		t.Run(v.Algorithm, func(t *testing.T) {
			password, secret := unhex(t, v.Password), unhex(t, v.Secret)
			f, err := parseFile(v.Keystore)
			if err != nil {
				t.Fatal(err)
			}
			if f.Algorithm.String() != v.Algorithm || f.KDF != v.KDF || f.KeyID.String() != v.KeyID ||
				hex.EncodeToString(f.salt[:]) != v.Salt || hex.EncodeToString(f.aad()) != v.AAD ||
				hex.EncodeToString(f.ciphertext[:]) != v.Ciphertext {
				t.Fatal("parsed metadata, AAD or ciphertext diverged")
			}
			if key := deriveKey(password, f.salt[:], f.KDF); !bytes.Equal(key, unhex(t, v.DerivedKey)) {
				t.Fatal("Argon2id output differs from reference")
			}
			fixed, err := encryptFile(f, password, [24]byte(unhex(t, v.Nonce)), secret)
			var compact bytes.Buffer
			if err := json.Compact(&compact, v.Keystore); err != nil {
				t.Fatal(err)
			}
			if err != nil || !bytes.Equal(fixed, compact.Bytes()) {
				t.Fatalf("fixed Salt/Nonce encoding differs from reference: %v", err)
			}
			key, err := Decrypt(v.Keystore, password)
			if err != nil {
				t.Fatal(err)
			}
			id, err := Identify(key.Public())
			if err != nil || id.String() != v.KeyID {
				t.Fatalf("unexpected decrypted KeyID: %v", err)
			}
			_, public, err := CanonicalPublicKey(key.Public())
			if err != nil || hex.EncodeToString(public) != v.PublicKey {
				t.Fatalf("unexpected decrypted public key: %v", err)
			}
			digest := crypto.Keccak256([]byte("keystore signing fixture"))
			switch k := key.(type) {
			case *ecdsa.PrivateKey:
				sig, err := crypto.Sign(digest, k)
				if err != nil || !crypto.VerifySignature(public, digest, sig[:64]) {
					t.Fatalf("secp256k1 restored key failed verification: %v", err)
				}
			case *mldsa.PrivateKey:
				sig, err := k.SignDeterministic(digest, nil)
				if err != nil || mldsa.Verify(k.PublicKey(), digest, sig, nil) != nil {
					t.Fatalf("ML-DSA restored key failed verification: %v", err)
				}
			default:
				t.Fatalf("wrong native key type %T", key)
			}
			data, err := Encrypt(key, password, LightKDFParams())
			if err != nil {
				t.Fatal(err)
			}
			reencrypted, err := parseFile(data)
			if err != nil || reencrypted.KeyID != id || reencrypted.salt == f.salt ||
				reencrypted.ciphertext == f.ciphertext {
				t.Fatalf("re-encryption changed identity or reused randomness: %v", err)
			}
			if _, err := Decrypt(data, password); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInvalidFilesNeverDeriveKey(t *testing.T) {
	v := vectors(t)[0]
	var compact bytes.Buffer
	if err := json.Compact(&compact, v.Keystore); err != nil {
		t.Fatal(err)
	}
	raw := compact.String()
	tests := []struct {
		name, value string
		err         error
	}{
		{"root", "[]", ErrInvalidFormat},
		{"null root", "null", ErrInvalidFormat},
		{"UTF-8", strings.Replace(raw, "secp256k1", string([]byte{255}), 1), ErrInvalidFormat},
		{"Unicode surrogate", strings.Replace(raw, "secp256k1", `\ud800`, 1), ErrInvalidFormat},
		{"BOM", "\ufeff" + raw, ErrInvalidFormat},
		{"trailing value", raw + "{}", ErrInvalidFormat},
		{"oversize", raw + strings.Repeat(" ", maxFileBytes), ErrInvalidFormat},
		{"unknown", strings.Replace(raw, `"version"`, `"extra":0,"version"`, 1), ErrInvalidFormat},
		{"duplicate", strings.Replace(raw, `"version"`, `"version":1,"version"`, 1), ErrInvalidFormat},
		{"escaped duplicate", strings.Replace(raw, `"memory"`, `"memor\u0079":65536,"memory"`, 1), ErrInvalidFormat},
		{"case", strings.Replace(raw, `"memory"`, `"Memory"`, 1), ErrInvalidFormat},
		{"missing", strings.Replace(raw, `"parallelism":4,`, "", 1), ErrInvalidFormat},
		{"null", strings.Replace(raw, `"parallelism":4`, `"parallelism":null`, 1), ErrInvalidFormat},
		{"exponent", strings.Replace(raw, `"parallelism":4`, `"parallelism":4e0`, 1), ErrInvalidFormat},
		{"fraction", strings.Replace(raw, `"parallelism":4`, `"parallelism":4.0`, 1), ErrInvalidFormat},
		{"signed zero", strings.Replace(raw, `"parallelism":4`, `"parallelism":-0`, 1), ErrInvalidFormat},
		{"stringified", strings.Replace(raw, `"parallelism":4`, `"parallelism":"4"`, 1), ErrInvalidFormat},
		{"overflow", strings.Replace(raw, `"parallelism":4`, `"parallelism":260`, 1), ErrInvalidFormat},
		{"uppercase hex", strings.Replace(raw, v.KeyID, strings.ToUpper(v.KeyID), 1), ErrInvalidFormat},
		{"hex prefix", strings.Replace(raw, v.KeyID, "0x"+v.KeyID, 1), ErrInvalidFormat},
		{"version", strings.Replace(raw, `"version":1`, `"version":2`, 1), ErrUnsupportedVersion},
		{"algorithm", strings.Replace(raw, "secp256k1", "Secp256k1", 1), ErrUnsupportedAlgorithm},
		{"zero KDF", strings.Replace(raw, `"memory":65536`, `"memory":0`, 1), ErrInvalidKDFParams},
		{"fractional lane memory", strings.Replace(raw, `"memory":65536`, `"memory":65537`, 1), ErrInvalidKDFParams},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decrypt([]byte(tc.value), nil, func([]byte, []byte, KDFParams) []byte {
				t.Fatal("invalid file reached Argon2id")
				return nil
			})
			if !errors.Is(err, tc.err) {
				t.Fatalf("got %v, want %v", err, tc.err)
			}
		})
	}
}

func TestKeystoreAuthentication(t *testing.T) {
	v := vectors(t)[0]
	f, err := parseFile(v.Keystore)
	if err != nil {
		t.Fatal(err)
	}
	derive := func(_, _ []byte, _ KDFParams) []byte { return unhex(t, v.DerivedKey) }
	var reordered map[string]json.RawMessage
	if err := json.Unmarshal(v.Keystore, &reordered); err != nil {
		t.Fatal(err)
	}
	reorderedBytes, err := json.MarshalIndent(reordered, "", "    ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decrypt(reorderedBytes, nil, derive); err != nil {
		t.Fatal("JSON order or whitespace affected authentication", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*fileData)
	}{
		{"algorithm", func(f *fileData) { f.Algorithm = MLDSA44 }},
		{"keyid", func(f *fileData) { f.KeyID[0] ^= 1 }},
		{"memory", func(f *fileData) { f.KDF.Memory *= 2 }},
		{"iterations", func(f *fileData) { f.KDF.Iterations++ }},
		{"parallelism", func(f *fileData) { f.KDF.Parallelism /= 2 }},
		{"salt", func(f *fileData) { f.salt[0] ^= 1 }},
		{"nonce", func(f *fileData) { f.ciphertext[0] ^= 1 }},
		{"ciphertext", func(f *fileData) { f.ciphertext[24] ^= 1 }},
		{"tag", func(f *fileData) { f.ciphertext[71] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := f
			tc.mutate(&changed)
			data, err := changed.marshal()
			if err != nil {
				t.Fatal(err)
			}
			if key, err := decrypt(data, nil, derive); key != nil || !errors.Is(err, ErrDecrypt) {
				t.Fatalf("tampered metadata authenticated: %v", err)
			}
		})
	}
	if key, err := Decrypt(v.Keystore, []byte("wrong")); key != nil || !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong password: %v", err)
	}
	password := unhex(t, v.Password)
	for _, tc := range []struct {
		name   string
		id     KeyID
		secret []byte
	}{
		{"mismatched identity", KeyID{1}, unhex(t, v.Secret)},
		{"invalid scalar", f.KeyID, make([]byte, secretSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := f
			changed.KeyID = tc.id
			data, err := encryptFile(changed, password, [24]byte{}, tc.secret)
			if err != nil {
				t.Fatal(err)
			}
			if key, err := decrypt(data, nil, derive); key != nil || !errors.Is(err, ErrDecrypt) {
				t.Fatalf("authenticated invalid secret accepted: %v", err)
			}
		})
	}
}

func TestInvalidNativeKeys(t *testing.T) {
	valid, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	inconsistent := *valid
	inconsistent.PublicKey = other.PublicKey
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Encrypt(&inconsistent, nil, LightKDFParams()); !errors.Is(err, ErrInvalidKey) {
		t.Fatal(err)
	}
	if _, err := Encrypt(p256, nil, LightKDFParams()); !errors.Is(err, ErrUnsupportedKey) {
		t.Fatal(err)
	}
	if _, err := Encrypt((*ecdsa.PrivateKey)(nil), nil, LightKDFParams()); !errors.Is(err, ErrInvalidKey) {
		t.Fatal(err)
	}
	if _, err := Encrypt(&mldsa.PrivateKey{}, nil, LightKDFParams()); !errors.Is(err, ErrInvalidKey) {
		t.Fatal(err)
	}
}

func TestKDFBounds(t *testing.T) {
	for _, tc := range []struct {
		p     KDFParams
		valid bool
	}{
		{LightKDFParams(), true}, {StandardKDFParams(), true}, {KDFParams{standardMemoryKiB, 3, 16}, true},
		{KDFParams{standardMemoryKiB, 4, 4}, false}, {KDFParams{standardMemoryKiB + 16, 3, 4}, false},
		{KDFParams{lightMemoryKiB - 16, 3, 4}, false}, {KDFParams{lightMemoryKiB, 2, 4}, false},
		{KDFParams{lightMemoryKiB, 11, 4}, false}, {KDFParams{lightMemoryKiB, 3, 0}, false},
		{KDFParams{lightMemoryKiB, 3, 17}, false}, {KDFParams{lightMemoryKiB, 3, 3}, false},
		{KDFParams{}, false},
	} {
		if got := tc.p.valid(); got != tc.valid {
			t.Errorf("%+v: got %v want %v", tc.p, got, tc.valid)
		}
	}
	if _, err := Encrypt(nil, nil, KDFParams{}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("zero Encrypt options do not select a valid default: %v", err)
	}
}

func FuzzKeystoreFormat(f *testing.F) {
	for _, v := range vectors(f) {
		f.Add([]byte(v.Keystore))
	}
	f.Add([]byte(`{"version":1}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		f, err := parseFile(data)
		if err != nil {
			return
		}
		if len(f.aad()) != aadSize || !f.KDF.valid() {
			t.Fatal("parser returned invalid metadata")
		}
		reencoded, err := f.marshal()
		if err != nil {
			t.Fatal(err)
		}
		same, err := parseFile(reencoded)
		if err != nil || same != f {
			t.Fatal("validated fields did not survive canonical encoding")
		}
	})
}

func BenchmarkKDF(b *testing.B) {
	for _, tc := range []struct {
		name string
		p    KDFParams
	}{
		{"Light", LightKDFParams()}, {"Standard", StandardKDFParams()},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				clear(deriveKey([]byte("benchmark"), make([]byte, saltSize), tc.p))
			}
		})
	}
}
