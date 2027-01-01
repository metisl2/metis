package dabuilder

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/prover"
	"github.com/metisl2/metis/storage"
)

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
	export := func(input protocol.ReplayRecord, out io.Writer) ([]prover.HistoryFact, error) {
		return rangeFacts(t.Context(), n, n.History().TransitionStream(), []protocol.ReplayRecord{input}, out)
	}
	want, err := export(inputs, nil)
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
	if got, err := export(candidate, nil); err != nil || !slices.Equal(got, want) {
		t.Fatalf("equivalent replay inputs gave %v, %v", got, err)
	}
	file, err := os.CreateTemp(t.TempDir(), "transitions")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if got, err := export(candidate, file); err != nil || !slices.Equal(got, want) {
		t.Fatal("transition export changed historical facts", err)
	}
	candidate.OriginalInput[0] ^= 1
	if _, err := export(candidate, file); err == nil {
		t.Fatal("exported different replay inputs")
	}
	if _, err := export(candidate, nil); err == nil {
		t.Fatal("accepted different replay inputs")
	}
	if n.Halted() || n.Head().H != r.Header.Height {
		t.Fatal("range verification changed the node")
	}
}

func TestExportBatchesTransitionStream(t *testing.T) {
	n := exportTestNode(t)
	heads, wires, _ := builderHistory(t)
	ctx := t.Context()
	archive, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archive.Close() }()
	var want bytes.Buffer
	for h := uint64(1); h <= 3; h++ {
		if err := n.Import(ctx, wires[h]); err != nil {
			t.Fatal(err)
		}
		record, err := n.Records().InstalledReplay(h)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.History().WriteTransition(ctx, &want, &record); err != nil {
			t.Fatal(err)
		}
	}
	// Both CL-only heights inherit E1, across the Prepared boundary.
	load := func(_ context.Context, h uint64) ([]byte, error) { return wires[h], nil }
	var batches []da.Prepared
	for _, span := range [][2]uint64{{0, 2}, {2, 3}} {
		policy := da.CollectionPolicy{Through: span[1], MaxWait: time.Minute, Compress: true}
		p, err := archive.Collect(ctx, heads[span[0]], da.SettlementTarget{}, v1Schedule, policy, load)
		if err != nil {
			t.Fatal(err)
		}
		batches = append(batches, p)
	}
	file, err := os.CreateTemp(t.TempDir(), "transitions")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	facts, err := exportBatches(ctx, n, archive, batches, v1Schedule, nil, file)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file.Name()); err != nil || !bytes.Equal(got, want.Bytes()) {
		t.Fatal("stream differs from independent transition exports", err)
	}
	batches[1].Parent.ConsensusRoot[0] ^= 1
	if _, err := exportBatches(ctx, n, archive, batches, v1Schedule, nil, nil); err == nil {
		t.Fatal("accepted a changed Prepared parent after a matching first Batch")
	}
	batches[1].Parent = heads[2]
	if err := n.PruneWitnesses(3, 3); err != nil {
		t.Fatal(err)
	}
	if got, err := exportBatches(ctx, n, archive, batches, v1Schedule, nil, nil); err != nil || !slices.Equal(got, facts) {
		t.Fatal("facts depend on retained Witnesses", got, err)
	}
	if _, err := exportBatches(ctx, n, archive, batches, v1Schedule, nil, file); !errors.Is(err, storage.ErrMissingRow) {
		t.Fatal("missing H3 Witness did not block transition export", err)
	}
}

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
	batch := func(raw ...[]byte) da.BatchManifest {
		t.Helper()
		m, _, err := da.BuildBatch(raw, v1Schedule)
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
