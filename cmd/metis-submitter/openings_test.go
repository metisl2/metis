package main

import (
	"crypto/mldsa"
	"crypto/rand"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func TestRangeFactsHistoricalSignatures(t *testing.T) {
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
	manifest := da.BatchManifest{StartHeight: r.Header.Height}
	want, err := rangeFacts(n, manifest, [][]byte{installed})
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
	candidate, err := protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rangeFacts(n, manifest, [][]byte{candidate}); err != nil || !slices.Equal(got, want) {
		t.Fatalf("equivalent historical proof gave %v, %v", got, err)
	}
	r.Winner.Signature[0] ^= 1
	candidate, err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rangeFacts(n, manifest, [][]byte{candidate}); !errors.Is(err, protocol.ErrInvalidSignatureValues) {
		t.Fatalf("invalid historical bid signature: %v", err)
	}
	r.Winner.Signature[0] ^= 1
	r.OriginalInput[0] ^= 1
	candidate, err = protocol.MarshalSSZ(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rangeFacts(n, manifest, [][]byte{candidate}); err == nil {
		t.Fatal("accepted different replay inputs")
	}
	if n.Halted() || n.Head().H != manifest.StartHeight {
		t.Fatal("range verification changed the node")
	}
}
