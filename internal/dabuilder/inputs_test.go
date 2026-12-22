package dabuilder

import (
	"crypto/mldsa"
	"crypto/rand"
	"os"
	"slices"
	"testing"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func TestRangeFactsUnsignedInputs(t *testing.T) {
	img, err := genesis.BuildApproved("../../spec/genesis", "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := img.Install(dir); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	installed, err := os.ReadFile("../../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Import(t.Context(), installed); err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(installed)
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	want, err := rangeFacts(t.Context(), n, []protocol.ReplayRecord{inputs}, nil)
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, 32)
	seed[31] = 1 // Genesis validator fixture.
	validator, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := protocol.SigningDigest(protocol.ResultSigning, &r.Header)
	if err != nil {
		t.Fatal(err)
	}
	signature, err := validator.Sign(rand.Reader, digest[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Signature = protocol.NativeSignature(signature)
	candidate, err := r.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rangeFacts(t.Context(), n, []protocol.ReplayRecord{candidate}, nil); err != nil || !slices.Equal(got, want) {
		t.Fatalf("equivalent replay inputs gave %v, %v", got, err)
	}
	file, err := os.CreateTemp(t.TempDir(), "transitions")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if got, err := rangeFacts(t.Context(), n, []protocol.ReplayRecord{candidate}, file); err != nil || !slices.Equal(got, want) {
		t.Fatal("transition export changed historical facts", err)
	}
	candidate.OriginalInput[0] ^= 1
	if _, err := rangeFacts(t.Context(), n, []protocol.ReplayRecord{candidate}, file); err == nil {
		t.Fatal("exported different replay inputs")
	}
	if _, err := rangeFacts(t.Context(), n, []protocol.ReplayRecord{candidate}, nil); err == nil {
		t.Fatal("accepted different replay inputs")
	}
	if n.Halted() || n.Head().H != r.Header.Height {
		t.Fatal("range verification changed the node")
	}
}
