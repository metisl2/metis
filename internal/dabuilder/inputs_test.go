package dabuilder

import (
	"crypto/mldsa"
	"crypto/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func exportTestNode(t *testing.T) *node.Node {
	t.Helper()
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
	t.Cleanup(func() { _ = n.Close() })
	return n
}

func TestFinalizedExportSelection(t *testing.T) {
	n := exportTestNode(t)
	dir := t.TempDir()
	testarchive.Extract(t, "../../spec/testvectors/normal-history.tar.gz", dir, "1.ssz", "2.ssz")
	published := testda.GenesisPublished(t, "../../spec/genesis")
	batch := func(raw ...[]byte) da.BatchManifest {
		t.Helper()
		m, _, err := da.BuildBatch(raw, v1Schedule, published, nil)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	var records [][]byte
	var prefix []publication.Settlement
	var split da.SettledManifests
	for _, name := range []string{"1.ssz", "2.ssz"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		head := n.Head()
		box, err := n.InstalledOutbox(head)
		if err != nil {
			t.Fatal(err)
		}
		m := batch(raw)
		var settlement publication.Settlement
		settlement.Accepted.StateAnchor = head.Anchor(box)
		settlement.Batches = []publication.Batch{{Manifest: m}}
		prefix = append(prefix, settlement)
		records = append(records, raw)
		split = append(split, m)
	}
	for _, selection := range []da.SettledManifests{split, split[1:]} {
		if err := matchFinalizedExport(n.History(), prefix, selection); err != nil {
			t.Fatal("rejected published selection", err)
		}
	}
	if err := matchFinalizedExport(n.History(), prefix, da.SettledManifests{batch(records...)}); err == nil {
		t.Fatal("exported a different partition of the same records")
	}
	prefix[0].Accepted.Outbox.Root[0] ^= 1
	if err := matchFinalizedExport(n.History(), prefix, split); err == nil {
		t.Fatal("matched final head despite a different intermediate Outbox")
	}
}

func TestRangeFactsUnsignedInputs(t *testing.T) {
	n := exportTestNode(t)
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
