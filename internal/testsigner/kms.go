package testsigner

import (
	"bytes"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

const KMSKeyARN = "arn:aws:kms:us-east-1:123456789012:key/metis-test"

// ServeKMS installs a local AWS SDK endpoint. reply may change a response or
// reject a request before the fixture writes a successful JSON reply.
func ServeKMS(t testing.TB, key *mldsa.PrivateKey, reply func(http.ResponseWriter, string, map[string]any) bool) {
	t.Helper()
	spki, err := x509.MarshalPKIXPublicKey(key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		var request struct {
			KeyID            string
			SigningAlgorithm string
			MessageType      string
			Message          []byte
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.KeyID != KMSKeyARN {
			t.Errorf("unexpected KMS request key or syntax: %v", err)
			http.Error(w, "wrong request", http.StatusBadRequest)
			return
		}
		action := r.Header.Get("X-Amz-Target")
		response := map[string]any{"KeyId": KMSKeyARN}
		switch action {
		case "TrentService.GetPublicKey":
			response["KeySpec"] = "ML_DSA_65"
			response["KeyUsage"] = "SIGN_VERIFY"
			response["SigningAlgorithms"] = []string{"ML_DSA_SHAKE_256"}
			response["PublicKey"] = bytes.Clone(spki)
		case "TrentService.Sign":
			if request.MessageType != "RAW" || request.SigningAlgorithm != "ML_DSA_SHAKE_256" || len(request.Message) != 32 {
				t.Error("unexpected KMS ML-DSA signing parameters")
				http.Error(w, "wrong algorithm or message", http.StatusBadRequest)
				return
			}
			// A fresh randomized native signature models KMS's lack of an
			// exact-response reconstruction contract.
			sig, err := key.Sign(nil, request.Message, nil)
			if err != nil {
				t.Error(err)
				http.Error(w, "sign", http.StatusInternalServerError)
				return
			}
			response["Signature"] = sig
			response["SigningAlgorithm"] = request.SigningAlgorithm
		default:
			t.Error("unexpected KMS operation", action)
			http.Error(w, "wrong operation", http.StatusBadRequest)
			return
		}
		if reply == nil || reply(w, action, response) {
			if err := json.NewEncoder(w).Encode(response); err != nil {
				t.Error(err)
			}
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	t.Setenv("AWS_ENDPOINT_URL_KMS", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
}
