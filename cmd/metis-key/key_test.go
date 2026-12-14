package main

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/internal/testrustack"
	"github.com/metisl2/metis/protocol"
)

func TestNativeKeyCommands(t *testing.T) {
	instance := common.Hash{1}
	beneficiary := common.Address{2}
	hub := common.Address{3}
	for _, backend := range []string{"file", "AWS KMS"} {
		t.Run(backend, func(t *testing.T) {
			var flags []string
			var publicKey *mldsa.PublicKey
			if backend == "AWS KMS" {
				testrustack.Configure(t)
				arn, pub := testrustack.CreateNativeKey(t, testrustack.KMS(t, testrustack.Region))
				publicKey = pub
				flags = []string{"--kms-key-arn", arn}
			} else {
				key, err := mldsa.GenerateKey(mldsa.MLDSA65())
				if err != nil {
					t.Fatal(err)
				}
				publicKey = key.PublicKey()
				dir := t.TempDir()
				file, password := filepath.Join(dir, "key.json"), filepath.Join(dir, "password")
				if err := os.WriteFile(password, []byte("test"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := keystore.Save(file, key, []byte("test"), keystore.LightKDFParams()); err != nil {
					t.Fatal(err)
				}
				flags = []string{"--key-file", file, "--password-file", password}
			}
			pub := protocol.SigningKey{Algorithm: protocol.MLDSA65Algorithm, PublicKey: publicKey.Bytes()}
			keyID := pub.ID(protocol.NetworkInstanceID(instance))
			run := func(action string, extra ...string) []byte {
				t.Helper()
				cmd := nativeKeyCommand()
				args := append([]string{action, "--instance", instance.Hex()}, flags...)
				cmd.SetArgs(append(args, extra...))
				var out bytes.Buffer
				cmd.SetOut(&out)
				if err := cmd.ExecuteContext(t.Context()); err != nil {
					t.Fatal(err)
				}
				return out.Bytes()
			}
			var output struct {
				Algorithm uint16
				PublicKey hexutil.Bytes
				KeyID     common.Hash
			}
			if err := json.Unmarshal(run("public"), &output); err != nil ||
				output.Algorithm != pub.Algorithm || output.KeyID != common.Hash(keyID) || !bytes.Equal(output.PublicKey, pub.PublicKey) {
				t.Fatal("wrong network-scoped identity", err)
			}
			proof, err := hexutil.Decode(strings.TrimSpace(string(run("genesis-proof", "--role", "validator", "--beneficiary", beneficiary.Hex()))))
			digest := protocol.ValidatorGenesisProofDigest(protocol.NetworkInstanceID(instance), beneficiary, pub)
			if err != nil || mldsa.Verify(publicKey, digest[:], proof, nil) != nil {
				t.Fatal("invalid Genesis proof", err)
			}
			proof, err = hexutil.Decode(strings.TrimSpace(string(run("genesis-proof", "--role", "sequencer", "--index", "0", "--owner", hub.Hex(), "--beneficiary", beneficiary.Hex()))))
			seq := protocol.SequencerGenesisProofDigest(protocol.NetworkInstanceID(instance), 0, hub, beneficiary, pub)
			if err != nil || mldsa.Verify(publicKey, seq[:], proof, nil) != nil || mldsa.Verify(publicKey, digest[:], proof, nil) == nil {
				t.Fatal("member zero proof does not bind sequencer role", err)
			}
			data, err := hexutil.Decode(strings.TrimSpace(string(run("reveal", "--hub", hub.Hex(), "--sequence", "42"))))
			if err != nil {
				t.Fatal(err)
			}
			var sidecar protocol.KeyRevealSidecar
			if err := protocol.UnmarshalSSZ(&sidecar, data); err != nil {
				t.Fatal(err)
			}
			request := protocol.HubRequest{Sequence: 42, Instance: instance, KeyID: keyID}
			if sidecar.Reveal.Sequence != request.Sequence || sidecar.Reveal.Algorithm != pub.Algorithm || sidecar.Reveal.KeyID != keyID || !bytes.Equal(sidecar.PublicKey, pub.PublicKey) {
				t.Fatal("reveal sidecar differs from the request and selected key")
			}
			policy := protocol.SignaturePolicyFor(testkeys.Profile)
			outcome, err := policy.VerifyKeyRevealWitness(protocol.NetworkInstanceID(instance), sidecar.Reveal, protocol.SignDigest(request.ProofDigest(hub)), &sidecar)
			if err != nil || outcome != protocol.KeyRevealValid {
				t.Fatal("invalid RequestHub opening", err)
			}
		})
	}
}

func TestGenesisProofRequiresTypedIdentity(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--role", "validator", "--index", "0"}, "validator"},
		{[]string{"--role", "validator", "--index", "64"}, "validator"},
		{[]string{"--role", "validator", "--owner", common.Address{1}.Hex()}, "validator"},
		{[]string{"--role", "sequencer", "--owner", common.Address{1}.Hex()}, "index"},
		{[]string{"--index", "0"}, "role"},
	} {
		cmd := nativeKeyCommand()
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		cmd.SetArgs(append([]string{"genesis-proof", "--key-file", "unused", "--password-file", "unused", "--instance", common.Hash{1}.Hex(), "--beneficiary", common.Address{2}.Hex()}, tc.args...))
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("args %q: %v", tc.args, err)
		}
	}
}
