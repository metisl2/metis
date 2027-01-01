package dabuilder

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

// Bind three consecutive publications to the signed backlog history and the versioned hashes of the full Blobs.
func TestBacklogSettlementVector(t *testing.T) {
	t.Chdir("../..")
	var history struct {
		Genesis genesis.Commitments
		Steps   []struct{ Record, Header hexutil.Bytes }
	}
	f, err := os.Open("spec/testvectors/requests/TestHubBacklogAcrossConsensusOnlyResults.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err = json.NewDecoder(f).Decode(&history); err != nil {
		t.Fatal(err)
	}
	image, err := genesis.BuildApproved("spec/genesis", "")
	if err != nil {
		t.Fatal(err)
	}
	if image.Commitments.GenesisBlockID != history.Genesis.GenesisBlockID {
		t.Fatal("unexpected genesis")
	}
	type batch struct {
		Manifest            hexutil.Bytes
		Post                protocol.Head
		BlobVersionedHashes []common.Hash
	}
	vector := struct {
		Genesis  genesis.Commitments
		Schedule genesis.DeploymentSchedule
		Ranges   []batch
	}{Genesis: history.Genesis, Schedule: image.DeploymentSchedule()}
	store, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	schedule := image.Schedule
	first, err := protocol.DecodeRecord(history.Steps[0].Record)
	if err != nil {
		t.Fatal(err)
	}
	parent := first.Open.Parent
	for _, end := range []uint64{1, 2, 5} {
		p, err := store.Collect(t.Context(), parent, da.SettlementTarget{Instance: crypto.Keccak256Hash([]byte("instance"))}, schedule, da.CollectionPolicy{Opening: testda.PublishedOpening, Through: end, MaxWait: time.Minute, Compress: false}, func(_ context.Context, h uint64) ([]byte, error) { return history.Steps[h-1].Record, nil })
		if err != nil {
			t.Fatal(err)
		}
		if p.Manifest.EndHeight != end {
			t.Fatal("requested publication boundary", p.Manifest)
		}
		rec, err := protocol.DecodeRecord(history.Steps[end-1].Record)
		if err != nil {
			t.Fatal(err)
		}
		var el types.Header
		if err := rlp.DecodeBytes(history.Steps[end-1].Header, &el); err != nil || el.Hash() != rec.Header.ExecutionHash {
			t.Fatal("execution header mismatch", err)
		}
		h := rec.Header
		parent = protocol.Head{H: end, E: el.Number.Uint64(), Time: h.Time, BlockID: p.Manifest.LastBlockID, ConsensusRoot: h.ConsensusRoot, ExecutionRoot: el.Root, ExecutionHash: h.ExecutionHash}
		raw, err := p.Manifest.ABIEncode()
		if err != nil {
			t.Fatal(err)
		}
		vector.Ranges = append(vector.Ranges, batch{raw, parent, p.BlobVersionedHashes})
	}
	body, err := json.MarshalIndent(vector, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, '\n')
	path := "spec/testvectors/da/backlog-ranges.json"
	if output := os.Getenv("METIS_EXPORT_BACKLOG_VECTOR"); output != "" {
		if output != "1" {
			path = output
		}
		if err = os.WriteFile(path, body, 0644); err != nil {
			t.Fatal(err)
		}
	}
	expected, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(expected, body) {
		t.Fatal("backlog settlement vector differs", err)
	}
}
