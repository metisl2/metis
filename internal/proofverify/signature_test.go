package proofverify

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

// These programs exercise only the local verifier process contract.
func TestSignatureVerifierBoundary(t *testing.T) {
	vec, err := jsonfile.Read[struct {
		ArtifactID common.Hash
		SSZ        hexutil.Bytes
	}]("../../spec/testvectors/da/proof-artifact.json")
	if err != nil {
		t.Fatal(err)
	}
	var a protocol.ProofArtifact
	if err := protocol.UnmarshalSSZ(&a, vec.SSZ); err != nil {
		t.Fatal(err)
	}
	id, err := a.ID()
	if err != nil || id != vec.ArtifactID {
		t.Fatal("artifact ID", id, err)
	}
	journal, err := protocol.ParseSignaturePublicValues(a.PublicValues)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		success    bool
	}{
		{"exact", "/usr/bin/cmp - request && /bin/cat response", true},
		{"short response", "/usr/bin/head -c 31 response", false},
		{"wrong request identity", "/usr/bin/head -c 32 request", false},
		{"extra", "/bin/cat response; echo extra", false},
		{"exit", "/bin/cat response; exit 1", false},
		{"timeout", "exec /bin/sleep 2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			if err := os.WriteFile("response", id[:], 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("request", vec.SSZ, 0600); err != nil {
				t.Fatal(err)
			}
			exe := []byte("#!/bin/sh\n" + tc.body + "\n")
			path := filepath.Join(dir, "verify")
			if err := os.WriteFile(path, exe, 0700); err != nil {
				t.Fatal(err)
			}
			c := SignatureConfig{Executable: path, ExecutableSHA256: sha256.Sum256(exe), NetworkInstanceID: journal.NetworkInstanceID, ProtocolVersion: journal.ProtocolVersion, SignatureProofVersion: journal.SignatureProofVersion, ProgramID: a.ProgramID, VerifyingKeyID: a.VerifyingKeyID, FormatID: a.FormatID, MaxProofBytes: 32, MaxConcurrent: 1, TimeoutMillis: 1000}
			v, err := NewSignatureVerifier(c)
			if err != nil {
				t.Fatal(err)
			}
			err = v.Verify(t.Context(), journal, &a)
			if (err == nil) != tc.success {
				t.Fatal(err)
			}
			c.ExecutableSHA256[0] ^= 1
			if _, err := NewSignatureVerifier(c); err == nil {
				t.Fatal("unpinned executable accepted")
			}
			if tc.name == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("expected verifier deadline", err)
			}
			if tc.success {
				for _, bad := range []struct {
					name   string
					change func(*protocol.SignaturePublicValues, *protocol.ProofArtifact)
					want   string
				}{
					{"proof version", func(j *protocol.SignaturePublicValues, _ *protocol.ProofArtifact) { j.SignatureProofVersion++ }, "outside local verifier route"},
					{"public values", func(j *protocol.SignaturePublicValues, _ *protocol.ProofArtifact) { j.AuthListCommitment[0] ^= 1 }, "differs from expected signature statement"},
					{"program", func(_ *protocol.SignaturePublicValues, a *protocol.ProofArtifact) { a.ProgramID[0] ^= 1 }, "differs from expected signature statement"},
					{"verifying key", func(_ *protocol.SignaturePublicValues, a *protocol.ProofArtifact) { a.VerifyingKeyID[0] ^= 1 }, "differs from expected signature statement"},
					{"format", func(_ *protocol.SignaturePublicValues, a *protocol.ProofArtifact) { a.FormatID[0] ^= 1 }, "differs from expected signature statement"},
				} {
					t.Run(bad.name, func(t *testing.T) {
						j, artifact := journal, a
						bad.change(&j, &artifact)
						if err := v.Verify(t.Context(), j, &artifact); err == nil || !strings.Contains(err.Error(), bad.want) {
							t.Fatal("wrong identity admission result", err)
						}
					})
				}
				// The fixture program compares its exact request. A well-framed
				// envelope with a shortened nonempty proof must reach it and fail.
				incomplete := a
				incomplete.Proof = a.Proof[:len(a.Proof)-1]
				var exit *exec.ExitError
				if err := v.Verify(t.Context(), journal, &incomplete); !errors.As(err, &exit) {
					t.Fatal("expected verifier process to reject the altered proof", err)
				}
			}
		})
	}
}
