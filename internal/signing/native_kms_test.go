package signing_test

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/testsigner"
)

func TestNativeKMS(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		mutate                        func(http.ResponseWriter, string, map[string]any) bool
		openFails, signFails, refused bool
	}{
		{name: "valid"},
		{name: "wrong key spec", openFails: true, mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.GetPublicKey" {
				response["KeySpec"] = "ML_DSA_44"
			}
			return true
		}},
		{name: "trailing SPKI", openFails: true, mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.GetPublicKey" {
				response["PublicKey"] = append(response["PublicKey"].([]byte), 0)
			}
			return true
		}},
		{name: "wrong ARN", signFails: true, mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.Sign" {
				response["KeyId"] = "wrong"
			}
			return true
		}},
		{name: "wrong response algorithm", signFails: true, mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.Sign" {
				response["SigningAlgorithm"] = "ECDSA_SHA_256"
			}
			return true
		}},
		{name: "wrong signature", signFails: true, mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.Sign" {
				response["Signature"].([]byte)[0] ^= 1
			}
			return true
		}},
		{name: "explicit denial", signFails: true, refused: true, mutate: func(w http.ResponseWriter, action string, _ map[string]any) bool {
			if action != "TrentService.Sign" {
				return true
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"AccessDeniedException","message":"fixture denied request"}`)
			return false
		}},
		{name: "expired session credentials", signFails: true, refused: true, mutate: func(w http.ResponseWriter, action string, _ map[string]any) bool {
			if action != "TrentService.Sign" {
				return true
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"__type":"ExpiredTokenException","message":"temporary credentials expired"}`)
			return false
		}},
		{name: "uncertain server failure with a refusal payload", signFails: true, mutate: func(w http.ResponseWriter, action string, _ map[string]any) bool {
			if action != "TrentService.Sign" {
				return true
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"__type":"ExpiredTokenException","message":"inconsistent server response"}`)
			return false
		}},
		{name: "uncertain service failure single dispatch", signFails: true, mutate: func(w http.ResponseWriter, action string, _ map[string]any) bool {
			if action != "TrentService.Sign" {
				return true
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"__type":"KeyUnavailableException","message":"fixture interrupted request"}`)
			return false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := mldsa.GenerateKey(mldsa.MLDSA65())
			if err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			testsigner.ServeKMS(t, key, func(w http.ResponseWriter, action string, response map[string]any) bool {
				if action == "TrentService.Sign" {
					requests.Add(1)
				}
				return tc.mutate == nil || tc.mutate(w, action, response)
			})
			backend, err := signing.OpenNativeKMS(t.Context(), testsigner.KMSKeyARN)
			if tc.openFails {
				if err == nil || requests.Load() != 0 {
					t.Fatal("invalid metadata opened", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if backend.Deterministic() || !bytes.Equal(backend.PublicKey(), key.PublicKey().Bytes()) ||
				!slices.Equal(backend.SupportedAlgorithms(), []signing.Algorithm{signing.MLDSA65}) {
				t.Fatal("unexpected remote capabilities")
			}
			if _, err := backend.SignDigest(t.Context(), signing.Secp256k1, common.Hash{}); !errors.Is(err, signing.ErrUnsupportedAlgorithm) || requests.Load() != 0 {
				t.Fatal("unsupported algorithm reached AWS", err)
			}
			digest := crypto.Keccak256Hash([]byte("native KMS test"))
			sig, err := backend.SignDigest(t.Context(), signing.MLDSA65, digest)
			if requests.Load() != 1 {
				t.Fatalf("Sign invoked %d times", requests.Load())
			}
			if tc.signFails {
				if sig != nil || err == nil || errors.Is(err, signing.ErrSigningRefused) != tc.refused {
					t.Fatalf("invalid response or classification: %v", err)
				}
				return
			}
			if err != nil || mldsa.Verify(key.PublicKey(), digest[:], sig, nil) != nil {
				t.Fatal("failed to sign the exact Metis digest", err)
			}
		})
	}
}

func TestNativeKMSRejectsSignatureOnDifferentDigest(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	wrongDigest := common.Hash{1}
	signature, err := key.Sign(nil, wrongDigest[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	testsigner.ServeKMS(t, key, func(_ http.ResponseWriter, action string, response map[string]any) bool {
		if action == "TrentService.Sign" {
			response["Signature"] = signature
		}
		return true
	})
	backend, err := signing.OpenNativeKMS(t.Context(), testsigner.KMSKeyARN)
	if err != nil {
		t.Fatal(err)
	}
	if sig, err := backend.SignDigest(t.Context(), signing.MLDSA65, common.Hash{2}); sig != nil || err == nil {
		t.Fatal("accepted a valid response signature for a different digest")
	}
}

type boundedKMSClient struct {
	t *testing.T
}

func (c boundedKMSClient) Do(request *http.Request) (*http.Response, error) {
	if request.Header.Get("X-Amz-Target") != "TrentService.Sign" {
		return http.DefaultClient.Do(request)
	}
	deadline, bounded := request.Context().Deadline()
	if !bounded || time.Until(deadline) <= 0 || time.Until(deadline) > 3*time.Second {
		c.t.Error("native Sign did not bound the HTTP request")
	}
	return nil, context.DeadlineExceeded
}

func TestNativeKMSSignDeadline(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	testsigner.ServeKMS(t, key, nil)
	backend, err := signing.OpenNativeKMS(t.Context(), testsigner.KMSKeyARN, config.WithHTTPClient(boundedKMSClient{t}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.SignDigest(t.Context(), signing.MLDSA65, common.Hash{1}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, signing.ErrSigningRefused) {
		t.Fatal("timeout was not preserved as an ambiguous signing outcome", err)
	}
}

func TestNativeKMSFailedCredentialRefreshDoesNotSendSign(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	testsigner.ServeKMS(t, key, func(_ http.ResponseWriter, action string, _ map[string]any) bool {
		if action == "TrentService.Sign" {
			requests.Add(1)
		}
		return true
	})
	expires := time.Now().Add(time.Minute)
	available := true
	errRefresh := errors.New("credential provider unavailable")
	provider := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		if !available {
			return aws.Credentials{}, errRefresh
		}
		return aws.Credentials{AccessKeyID: "fixture", SecretAccessKey: "fixture", CanExpire: true, Expires: expires}, nil
	})
	// Force credential refresh before Sign. GetPublicKey accepts the first
	// credential, which the SDK considers expired on the next retrieval.
	backend, err := signing.OpenNativeKMS(t.Context(), testsigner.KMSKeyARN,
		config.WithCredentialsProvider(provider),
		config.WithCredentialsCacheOptions(func(o *aws.CredentialsCacheOptions) {
			o.ExpiryWindow = 2 * time.Minute
		}))
	if err != nil {
		t.Fatal(err)
	}
	available = false
	if _, err := backend.SignDigest(t.Context(), signing.MLDSA65, common.Hash{1}); !errors.Is(err, signing.ErrSigningRefused) ||
		!errors.Is(err, errRefresh) || requests.Load() != 0 {
		t.Fatalf("credential refresh failure appeared to dispatch Sign: %d requests, err %v", requests.Load(), err)
	}
}
