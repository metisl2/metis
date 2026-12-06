package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
)

func TestGenerate(t *testing.T) {
	dir := t.TempDir()
	passwordPath := filepath.Join(dir, "password")
	if err := os.WriteFile(passwordPath, []byte("fixture password \r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, algorithm := range []signing.Algorithm{signing.Secp256k1, signing.MLDSA44, signing.MLDSA65, signing.MLDSA87} {
		t.Run(algorithm.String(), func(t *testing.T) {
			file := filepath.Join(dir, algorithm.String()+".json")
			run := func() ([]byte, error) {
				cmd := keystoreCommand()
				cmd.SilenceErrors, cmd.SilenceUsage = true, true
				cmd.SetArgs([]string{"generate", "--algorithm", algorithm.String(), "--key-file", file, "--password-file", passwordPath, "--light"})
				var output bytes.Buffer
				cmd.SetOut(&output)
				err := cmd.Execute()
				return output.Bytes(), err
			}
			output, err := run()
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Algorithm, KeyID string
				PublicKey        hexutil.Bytes
				Address          *common.Address
			}
			if err := json.Unmarshal(output, &result); err != nil {
				t.Fatal(err)
			}
			key, err := keystore.Load(file, []byte("fixture password "))
			if err != nil {
				t.Fatal(err)
			}
			id, err := keystore.Identify(key.Public())
			if err != nil {
				t.Fatal(err)
			}
			a, public, err := keystore.CanonicalPublicKey(key.Public())
			if err != nil || a != algorithm || result.Algorithm != a.String() || !bytes.Equal(public, result.PublicKey) || result.KeyID != id.String() {
				t.Fatalf("public metadata differs from the generated key: %v", err)
			}
			if algorithm == signing.Secp256k1 {
				if result.Address == nil {
					t.Fatal("missing Ethereum address")
				}
				if _, err := signing.OpenKeystore(file, passwordPath, *result.Address); err != nil {
					t.Fatal(err)
				}
			} else if result.Address != nil {
				t.Fatal("ML-DSA reported an Ethereum address")
			}
			if output, err := run(); !errors.Is(err, os.ErrExist) || len(output) != 0 {
				t.Fatal("existing destination was not rejected", err)
			}
		})
	}
	if err := os.WriteFile(passwordPath, []byte("\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := keystoreCommand()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"generate", "--algorithm", "ml-dsa-65", "--key-file", filepath.Join(dir, "empty"), "--password-file", passwordPath})
	if err := cmd.Execute(); err == nil || err.Error() != "empty key password" {
		t.Fatalf("empty password: %v", err)
	}
}
