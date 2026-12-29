package dabuilder

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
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
	inputs, err := r.PublicReplay()
	if err != nil {
		t.Fatal(err)
	}
	want, err := rangeFacts(t.Context(), n, []protocol.PublicReplay{inputs}, nil, nil)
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
	candidate, err := r.PublicReplay()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rangeFacts(t.Context(), n, []protocol.PublicReplay{candidate}, nil, nil); err != nil || !slices.Equal(got, want) {
		t.Fatalf("equivalent replay inputs gave %v, %v", got, err)
	}
	open := func(p protocol.PublicReplay) (protocol.NativeReplay, error) { return p.OpenNative(nil) }
	file, err := os.CreateTemp(t.TempDir(), "transitions")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if got, err := rangeFacts(t.Context(), n, []protocol.PublicReplay{candidate}, file, open); err != nil || !slices.Equal(got, want) {
		t.Fatal("transition export changed historical facts", err)
	}
	r.OriginalInput[0] ^= 1
	if _, err := r.PublicReplay(); err == nil {
		t.Fatal("accepted altered candidate")
	}
	r.OriginalInput[0] ^= 1
	r.Header.Time++
	candidate, err = r.PublicReplay()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rangeFacts(t.Context(), n, []protocol.PublicReplay{candidate}, file, open); err == nil {
		t.Fatal("exported different replay inputs")
	}
	if _, err := rangeFacts(t.Context(), n, []protocol.PublicReplay{candidate}, nil, nil); err == nil {
		t.Fatal("accepted different replay inputs")
	}
	if n.Halted() || n.Head().H != r.Header.Height {
		t.Fatal("range verification changed the node")
	}
}

// The producer still has the genuine signed original and failure witness.
// Neither may hide an incomplete Prepared task from the State worker.
func TestInvalidCandidateExport(t *testing.T) {
	fixture := os.Getenv("METIS_CUSTODY_WINDOW")
	if fixture == "" {
		t.Skip("requires the custody settlement gate")
	}
	t.Chdir("../..")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := func(name string) string { return filepath.Join(fixture, name) }
	archive, producer := t.TempDir(), t.TempDir()
	check(os.CopyFS(archive, os.DirFS(path("archive"))))
	check(os.CopyFS(producer, os.DirFS(path("producer"))))
	var ids []common.Hash
	for _, name := range []string{"first", "next"} {
		p, err := jsonfile.Read[da.Prepared](path(name + ".batch.json"))
		check(err)
		ids = append(ids, p.ID)
	}
	tail, err := jsonfile.Read[publication.Settlement](path("next.verified-publication.json"))
	check(err)
	raw, err := os.ReadFile(path("history/99.ssz"))
	check(err)
	record, err := protocol.DecodeRecord(raw)
	check(err)
	control := t.TempDir()
	var output bytes.Buffer
	export := func(dir string, private bool) error {
		output.Reset()
		opts := ExportOptions{L1Evidence: path("publication-evidence-next"), AcceptedID: tail.AcceptedID, Blobs: filepath.Join(dir, "public.blobs")}
		if private {
			opts.Transitions = filepath.Join(dir, "private.jsonl")
		}
		return ExportInputs(t.Context(), &output, archive, producer, path("source"), path("route.json"), opts, ids)
	}
	check(export(control, true))
	summary := bytes.Clone(output.Bytes())
	rows, err := os.ReadFile(filepath.Join(control, "private.jsonl"))
	check(err)
	lines := bytes.Split(bytes.TrimSpace(rows), []byte{'\n'})
	if len(lines) != 200 || bytes.Count(rows, []byte(`"InvalidCandidate"`)) != 1 {
		t.Fatal("wrong candidate coverage")
	}
	var at struct{ InvalidCandidate, Replay hexutil.Bytes }
	check(json.Unmarshal(lines[98], &at))
	public, err := record.PublicReplay()
	check(err)
	expected, err := public.MarshalSSZ()
	check(err)
	if public.Kind() != protocol.InvalidPayload || !bytes.Equal(expected, at.Replay) || !bytes.Equal(at.InvalidCandidate, record.OriginalInput) {
		t.Fatal("export did not separate H99 public and private inputs")
	}
	db, err := pebble.New(archive, 16, 16, "", false)
	check(err)
	key := append([]byte{'o'}, crypto.Keccak256([]byte{byte(da.InvalidCandidateInput)}, record.OriginalInput)...)
	check(db.Delete(key))
	check(db.Close())
	blocked := t.TempDir()
	if err := export(blocked, true); err == nil || !strings.Contains(err.Error(), ids[0].Hex()+" invalid candidate H99") {
		t.Fatal("missing frozen H99 did not stop export", err)
	}
	entries, err := os.ReadDir(blocked)
	check(err)
	if output.Len() != 0 || len(entries) != 0 {
		t.Fatal("partial export exposed", entries)
	}
	// Public export still verifies both original carriers without the object.
	check(export(blocked, false))
	read := func(dir string) []byte {
		raw, err := os.ReadFile(filepath.Join(dir, "public.blobs"))
		check(err)
		return raw
	}
	if !bytes.Equal(summary, output.Bytes()) || !bytes.Equal(read(control), read(blocked)) {
		t.Fatal("private storage changed public export")
	}
}
