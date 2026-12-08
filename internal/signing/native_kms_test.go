package signing_test

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/testrustack"
)

type kmsHTTPClient func(*http.Request) (*http.Response, error)

func (f kmsHTTPClient) Do(r *http.Request) (*http.Response, error) { return f(r) }

// Intercept Rustack's replies only for faults the service cannot produce.
func faultKMSResponse(action string, response *http.Response, mutate func(http.ResponseWriter, string, map[string]any) bool) (*http.Response, error) {
	defer func() { _ = response.Body.Close() }()
	var payload map[string]any
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, err
	}
	for _, field := range []string{"Signature", "PublicKey"} {
		if encoded, ok := payload[field].(string); ok {
			raw, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				return nil, err
			}
			payload[field] = raw
		}
	}
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Content-Type", "application/x-amz-json-1.1")
	if mutate(recorder, action, payload) {
		if err := json.NewEncoder(recorder).Encode(payload); err != nil {
			return nil, err
		}
	}
	return recorder.Result(), nil
}

func TestNativeKMS(t *testing.T) {
	testrustack.Configure(t)
	client := testrustack.KMS(t, testrustack.Region)
	arn, key := testrustack.CreateNativeKey(t, client)
	t.Run("wrong key spec", func(t *testing.T) {
		wrongARN, _ := testrustack.CreateKey(t, client, kmstypes.KeySpecMlDsa44)
		if wrong, err := signing.OpenNativeKMS(t.Context(), wrongARN); wrong != nil || err == nil ||
			err.Error() != "KMS key metadata differs from signing profile" {
			t.Fatalf("expected ML-DSA-44 key to fail ML-DSA-65 binding: %v", err)
		}
	})
	digest := crypto.Keccak256Hash([]byte("native KMS test"))
	for _, tc := range []struct {
		name               string
		mutate             func(http.ResponseWriter, string, map[string]any) bool
		openFails, refused bool
		wantError          string
		wantStatus         int
	}{
		{name: "valid"},
		{name: "trailing SPKI", openFails: true, wantError: "invalid KMS subject public key:", mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.GetPublicKey" {
				response["PublicKey"] = append(response["PublicKey"].([]byte), 0)
			}
			return true
		}},
		{name: "wrong ARN", wantError: "unexpected KMS signing key or algorithm", mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.Sign" {
				response["KeyId"] = "wrong"
			}
			return true
		}},
		{name: "wrong response algorithm", wantError: "unexpected KMS signing key or algorithm", mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.Sign" {
				response["SigningAlgorithm"] = "ECDSA_SHA_256"
			}
			return true
		}},
		{name: "wrong signature", wantError: "invalid ML-DSA-65 KMS signature:", mutate: func(_ http.ResponseWriter, action string, response map[string]any) bool {
			if action == "TrentService.Sign" {
				response["Signature"].([]byte)[0] ^= 1
			}
			return true
		}},
		{name: "explicit denial", refused: true, wantError: "AccessDeniedException", wantStatus: http.StatusBadRequest, mutate: func(w http.ResponseWriter, action string, _ map[string]any) bool {
			if action != "TrentService.Sign" {
				return true
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"AccessDeniedException","message":"fixture denied request"}`)
			return false
		}},
		{name: "expired session credentials", refused: true, wantError: "ExpiredTokenException", wantStatus: http.StatusForbidden, mutate: func(w http.ResponseWriter, action string, _ map[string]any) bool {
			if action != "TrentService.Sign" {
				return true
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"__type":"ExpiredTokenException","message":"temporary credentials expired"}`)
			return false
		}},
		{name: "uncertain server failure with a refusal payload", wantError: "ExpiredTokenException", wantStatus: http.StatusInternalServerError, mutate: func(w http.ResponseWriter, action string, _ map[string]any) bool {
			if action != "TrentService.Sign" {
				return true
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"__type":"ExpiredTokenException","message":"inconsistent server response"}`)
			return false
		}},
		{name: "uncertain service failure single dispatch", wantError: "KeyUnavailableException", wantStatus: http.StatusServiceUnavailable, mutate: func(w http.ResponseWriter, action string, _ map[string]any) bool {
			if action != "TrentService.Sign" {
				return true
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"__type":"KeyUnavailableException","message":"fixture interrupted request"}`)
			return false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			transport := kmsHTTPClient(func(r *http.Request) (*http.Response, error) {
				action := r.Header.Get("X-Amz-Target")
				if action == "TrentService.Sign" {
					requests.Add(1)
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					_ = r.Body.Close()
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var input kms.SignInput
					if err := json.Unmarshal(raw, &input); err != nil || aws.ToString(input.KeyId) != arn ||
						input.MessageType != kmstypes.MessageTypeRaw || input.SigningAlgorithm != kmstypes.SigningAlgorithmSpecMlDsaShake256 ||
						!bytes.Equal(input.Message, digest[:]) {
						t.Errorf("unexpected native Sign request: %v", err)
					}
				}
				response, err := http.DefaultClient.Do(r)
				faultAction := "TrentService.Sign"
				if tc.openFails {
					faultAction = "TrentService.GetPublicKey"
				}
				if tc.mutate == nil || action != faultAction {
					return response, err
				}
				if err != nil || response.StatusCode != http.StatusOK {
					t.Errorf("Rustack failed before the %s fault could be injected: %v", action, err)
					return response, err
				}
				return faultKMSResponse(action, response, tc.mutate)
			})
			backend, err := signing.OpenNativeKMS(t.Context(), arn, config.WithHTTPClient(transport))
			if tc.openFails {
				if backend != nil || err == nil || !strings.HasPrefix(err.Error(), tc.wantError) || requests.Load() != 0 {
					t.Fatal("invalid metadata opened", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if backend.Deterministic() || !bytes.Equal(backend.PublicKey(), key.Bytes()) ||
				!slices.Equal(backend.SupportedAlgorithms(), []signing.Algorithm{signing.MLDSA65}) {
				t.Fatal("unexpected remote capabilities")
			}
			if _, err := backend.SignDigest(t.Context(), signing.Secp256k1, common.Hash{}); !errors.Is(err, signing.ErrUnsupportedAlgorithm) || requests.Load() != 0 {
				t.Fatal("unsupported algorithm reached AWS", err)
			}
			sig, err := backend.SignDigest(t.Context(), signing.MLDSA65, digest)
			if requests.Load() != 1 {
				t.Fatalf("Sign invoked %d times", requests.Load())
			}
			if tc.wantError != "" {
				if sig != nil || err == nil || errors.Is(err, signing.ErrSigningRefused) != tc.refused {
					t.Fatalf("invalid response or classification: %v", err)
				}
				if tc.wantStatus == 0 {
					if !strings.HasPrefix(err.Error(), tc.wantError) {
						t.Fatalf("expected %s, got %v", tc.wantError, err)
					}
				} else {
					api, hasCode := errors.AsType[smithy.APIError](err)
					response, hasStatus := errors.AsType[*smithyhttp.ResponseError](err)
					if !hasCode || !hasStatus || api.ErrorCode() != tc.wantError || response.HTTPStatusCode() != tc.wantStatus {
						t.Fatalf("expected status %d with code %s, got %v", tc.wantStatus, tc.wantError, err)
					}
				}
				return
			}
			if err != nil || mldsa.Verify(key, digest[:], sig, nil) != nil {
				t.Fatal("failed to sign the exact Metis digest", err)
			}
		})
	}
}

func TestNativeKMSRejectsSignatureOnDifferentDigest(t *testing.T) {
	testrustack.Configure(t)
	client := testrustack.KMS(t, testrustack.Region)
	arn, _ := testrustack.CreateNativeKey(t, client)
	wrongDigest := common.Hash{1}
	wrong, err := client.Sign(t.Context(), &kms.SignInput{
		KeyId: &arn, Message: wrongDigest[:], MessageType: kmstypes.MessageTypeRaw,
		SigningAlgorithm: kmstypes.SigningAlgorithmSpecMlDsaShake256,
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := kmsHTTPClient(func(r *http.Request) (*http.Response, error) {
		response, err := http.DefaultClient.Do(r)
		if err != nil || r.Header.Get("X-Amz-Target") != "TrentService.Sign" || response.StatusCode != http.StatusOK {
			return response, err
		}
		return faultKMSResponse("TrentService.Sign", response, func(_ http.ResponseWriter, _ string, payload map[string]any) bool {
			payload["Signature"] = wrong.Signature
			return true
		})
	})
	backend, err := signing.OpenNativeKMS(t.Context(), arn, config.WithHTTPClient(transport))
	if err != nil {
		t.Fatal(err)
	}
	if sig, err := backend.SignDigest(t.Context(), signing.MLDSA65, common.Hash{2}); sig != nil || err == nil || !strings.HasPrefix(err.Error(), "invalid ML-DSA-65 KMS signature:") {
		t.Fatal("expected signature on a different digest to fail verification", err)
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
	testrustack.Configure(t)
	arn, _ := testrustack.CreateNativeKey(t, testrustack.KMS(t, testrustack.Region))
	backend, err := signing.OpenNativeKMS(t.Context(), arn, config.WithHTTPClient(boundedKMSClient{t}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.SignDigest(t.Context(), signing.MLDSA65, common.Hash{1}); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, signing.ErrSigningRefused) {
		t.Fatal("timeout was not preserved as an ambiguous signing outcome", err)
	}
}

func TestNativeKMSFailedCredentialRefreshDoesNotSendSign(t *testing.T) {
	testrustack.Configure(t)
	arn, _ := testrustack.CreateNativeKey(t, testrustack.KMS(t, testrustack.Region))
	var requests atomic.Int32
	transport := kmsHTTPClient(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Amz-Target") == "TrentService.Sign" {
			requests.Add(1)
		}
		return http.DefaultClient.Do(r)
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
	backend, err := signing.OpenNativeKMS(t.Context(), arn, config.WithHTTPClient(transport),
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
