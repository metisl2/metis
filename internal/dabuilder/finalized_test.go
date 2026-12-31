package dabuilder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/replay"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

// Rebuild the two actual settlements from an independent signed import,
// then offer the same tasks from a node that never had sidecars.
func TestFinalizedPreparedReuse(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the two settlements from tools/da/settlement-ranges.sh")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fixture, err := filepath.Abs(fixture)
	check(err)
	t.Chdir("../..")
	ctx := t.Context()
	source, history := filepath.Join(fixture, "source"), filepath.Join(fixture, "history")
	route, evidence := filepath.Join(fixture, "route.json"), filepath.Join(fixture, "publication-evidence-next")
	image, err := genesis.BuildApproved(source, "contracts/out")
	check(err)
	target, err := jsonfile.Read[struct{ AcceptedID common.Hash }](filepath.Join(fixture, "next.accepted.json"))
	check(err)
	want, err := jsonfile.Read[protocol.Head](filepath.Join(history, "head.json"))
	check(err)
	original, store, dst := t.TempDir(), t.TempDir(), t.TempDir()
	_, err = replay.Signed(ctx, image, original, history, history, want.H, false, &want)
	check(err)
	signed, err := node.OpenNode(original, image)
	check(err)
	box, err := signed.InstalledOutbox(want)
	check(err)
	deployment, err := jsonfile.Read[struct {
		Address  common.Address
		Instance common.Hash
	}](route)
	check(err)
	authority := image.SourceAuthority()
	owner := da.SettlementTarget{ChainID: authority.Chain.ChainID.String(), GenesisHash: authority.Genesis, Address: deployment.Address, Instance: deployment.Instance}
	frozen := freezeSignedRanges(t, signed, image, store, owner)
	check(signed.Close())

	pubs, err := publication.VerifyFinalized(ctx, image, route, evidence, want.H, target.AcceptedID, publication.ExactEndpoint)
	check(err)
	if len(pubs) != len(frozen) {
		t.Fatal("expected two authenticated intervals")
	}
	blobs := publicationBlobs(t, image, fixture, pubs, frozen)
	// Never give the unsigned workspace the signed record directory.
	native := t.TempDir()
	for h := uint64(1); h <= want.H; h++ {
		name := strconv.FormatUint(h, 10) + ".history.json"
		raw, err := os.ReadFile(filepath.Join(history, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		check(err)
		check(os.WriteFile(filepath.Join(native, name), raw, 0600))
	}
	var report bytes.Buffer
	for _, resume := range []bool{false, true} {
		report.Reset()
		check(replay.Finalized(ctx, &report, image, dst, native, "", resume, pubs, blobs))
		var result struct {
			CommonHead       protocol.Head
			VerifiedThrough  uint64
			TargetAcceptedID common.Hash
			Gap              *json.RawMessage
		}
		check(json.Unmarshal(report.Bytes(), &result))
		if result.Gap != nil || result.CommonHead != want || result.TargetAcceptedID != target.AcceptedID || result.VerifiedThrough != want.H {
			t.Fatal("incomplete recovery", report.String())
		}
		verifyPreparedReuse(t, image, dst, store, owner, want, box, frozen)
		// Reopening a fully verified target needs no further download.
		blobs = replay.BlobSources{}
	}
	// Re-export without a live settlement RPC or any signed source.
	var summary bytes.Buffer
	opts := ExportOptions{L1Evidence: evidence, AcceptedID: target.AcceptedID, Blobs: filepath.Join(t.TempDir(), "export.blobs"), Transitions: filepath.Join(t.TempDir(), "export.jsonl")}
	ids := []common.Hash{frozen[0].ID, frozen[1].ID}
	check(ExportInputs(ctx, &summary, store, dst, source, route, opts, ids))
	var result struct {
		Target     da.SettlementTarget
		Post       protocol.Head
		PostOutbox protocol.OutboxCheckpoint
	}
	check(json.Unmarshal(summary.Bytes(), &result))
	if result.Target != owner || result.Post != want || result.PostOutbox != box {
		t.Fatal("offline export differs from signed settlement", result)
	}
	exported, err := os.ReadFile(opts.Blobs)
	check(err)
	if !bytes.Equal(exported, bytes.Join([][]byte{frozen[0].blob[:], frozen[1].blob[:]}, nil)) {
		t.Fatal("changed Blob order or contents")
	}
	lines, err := os.ReadFile(opts.Transitions)
	check(err)
	if bytes.Count(lines, []byte{'\n'}) != 5 {
		t.Fatal("incomplete transitions")
	}
	t.Logf("Verified H%d/E%d %s, AcceptedID %s, Batches %s and %s", want.H, want.E, want.BlockID, target.AcceptedID, frozen[0].ID, frozen[1].ID)
}

type frozenRange struct {
	da.Prepared
	blob       kzg4844.Blob
	signatures map[uint64][]byte
}

func freezeSignedRanges(t *testing.T, signed *node.Node, image *genesis.Image, dir string, target da.SettlementTarget) []frozenRange {
	t.Helper()
	a, err := da.OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	installed := signed.Records()
	load := func(_ context.Context, h uint64) ([]byte, error) { return installed.InstalledRecord(h) }
	var frozen []frozenRange
	parent := installed.GenesisHead()
	for _, end := range []uint64{2, 5} {
		policy := da.CollectionPolicy{Through: end, Compress: true, MaxWait: time.Minute}
		p, err := a.Collect(t.Context(), parent, target, image.Schedule, policy, load)
		if err != nil || p.Manifest.EndHeight != end || p.Manifest.BlobCount() != 1 || p.PreparedAt.IsZero() {
			t.Fatal("unexpected frozen range", p, err)
		}
		blob, err := a.Blob(p.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		inputs := make(map[uint64][]byte)
		for h := parent.H + 1; h <= end; h++ {
			inputs[h], err = a.PreparedInput(p.ID, h, da.SignatureInput)
			if err != nil || len(inputs[h]) == 0 {
				t.Fatal("missing original signature", h, err)
			}
		}
		frozen = append(frozen, frozenRange{p, blob, inputs})
		parent, err = installed.InstalledHeadAt(end)
		if err != nil {
			t.Fatal(err)
		}
	}
	return frozen
}

func publicationBlobs(t *testing.T, image *genesis.Image, fixture string, pubs []publication.Settlement, frozen []frozenRange) replay.BlobSources {
	t.Helper()
	responses := map[string][]hexutil.Bytes{}
	authority := image.SourceAuthority()
	for i, name := range []string{"first", "next"} {
		if len(pubs[i].Batches) != 1 {
			t.Fatal("expected one Batch per interval")
		}
		batch := pubs[i].Batches[0]
		b := &frozen[i]
		raw, err := os.ReadFile(filepath.Join(fixture, name+".blobs"))
		if err != nil || !bytes.Equal(raw, b.blob[:]) || b.ID != batch.BatchID || b.Manifest != batch.Manifest || !reflect.DeepEqual(b.BlobVersionedHashes, batch.BlobVersionedHashes) {
			t.Fatal("signed freeze differs from archived publication", name, b.ID, batch.BatchID, err)
		}
		location := batch.BeaconBlobs[0][0]
		slot := (location.Timestamp - authority.BeaconGenesis.Time) / authority.SlotSeconds
		path := "/eth/v1/beacon/blobs/" + strconv.FormatUint(slot, 10)
		data := responses[path]
		for len(data) <= location.Index {
			data = append(data, nil)
		}
		data[location.Index] = raw
		responses[path] = data
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string][]hexutil.Bytes{"data": data})
	}))
	t.Cleanup(server.Close)
	return replay.BlobSources{Beacon: []l1source.Reference{{BeaconURL: server.URL}}}
}

func verifyPreparedReuse(t *testing.T, image *genesis.Image, dst, store string, owner da.SettlementTarget, want protocol.Head, box protocol.OutboxCheckpoint, frozen []frozenRange) {
	t.Helper()
	recovered, err := node.OpenNode(dst, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := recovered.Close(); err != nil {
			t.Error(err)
		}
	}()
	got, err := recovered.InstalledOutbox(recovered.Head())
	if err != nil || recovered.Head() != want || got != box || recovered.Halted() {
		t.Fatal("restored Head or Outbox differs", err)
	}
	records := recovered.Records()
	for h := uint64(1); h <= want.H; h++ {
		if _, err := records.InstalledRecord(h); !errors.Is(err, chainview.ErrSignedRecordUnavailable) {
			t.Fatal("expected unsigned source", h, err)
		}
	}
	a, err := da.OpenArchive(store, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	}()
	second := owner
	second.Instance[0] ^= 1
	policy := da.CollectionPolicy{Through: want.H, MaxWait: time.Minute, ReadInstalled: func(_ context.Context, h uint64) ([]byte, error) {
		t.Fatalf("reuse requested a signed record at H%d", h)
		return nil, nil
	}}
	for i := range frozen {
		b := &frozen[i]
		var out bytes.Buffer
		err = buildRange(t.Context(), &out, a, image.Schedule, b.Parent, second, policy, records.InstalledHeadAt, true)
		if err != nil {
			t.Fatal(err)
		}
		var selected da.Prepared
		if err = json.Unmarshal(out.Bytes(), &selected); err != nil || !reflect.DeepEqual(selected, b.Prepared) {
			t.Fatal("changed frozen task", b.ID, err)
		}
		if blob, err := a.Blob(b.ID, 0); err != nil || blob != b.blob {
			t.Fatal("changed Blob", b.ID, err)
		}
		for h, signature := range b.signatures {
			if raw, err := a.PreparedInput(b.ID, h, da.SignatureInput); err != nil || !bytes.Equal(raw, signature) {
				t.Fatal("changed signing material", h, err)
			}
		}
	}
	for _, target := range []da.SettlementTarget{owner, second} {
		end, err := a.CoveredHead(records.GenesisHead(), target, image.Schedule, records.InstalledHeadAt)
		if err != nil || end != want {
			t.Fatal("lost target selection", target, err)
		}
	}
}
