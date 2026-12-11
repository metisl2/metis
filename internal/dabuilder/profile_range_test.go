package dabuilder

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

// Cross the two scheduled STF boundaries using the same signed records as the
// native and Rust replay tests. The Foundry consumer verifies the KZG openings.
func TestDeferredProfileSettlementVector(t *testing.T) {
	t.Chdir("../..")
	var history struct {
		Genesis     genesis.Commitments
		HubUpgrades genesis.HubSchedule
		Steps       []struct{ Record, Header hexutil.Bytes }
	}
	f, err := os.Open("spec/testvectors/requests/TestDeferredHubUpgrades.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = z.Close() }()
	if err = json.NewDecoder(z).Decode(&history); err != nil {
		t.Fatal(err)
	}
	m, err := jsonfile.Read[genesis.Manifest]("spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	m.HubUpgrades = history.HubUpgrades
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := t.TempDir() + "/manifest.json"
	if err = os.WriteFile(file, body, 0600); err != nil {
		t.Fatal(err)
	}
	image, err := genesis.Build(file, "spec/genesis/authority.json", "spec/genesis/evidence.json", "contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	if image.Commitments.GenesisBlockID != history.Genesis.GenesisBlockID {
		t.Fatal("unexpected genesis")
	}
	type batch struct {
		Manifest hexutil.Bytes
		Post     protocol.Head
		Opening  opening
	}
	vector := struct {
		Genesis  genesis.Commitments
		Profiles []genesis.SourceProfileRange
		Ranges   []batch
	}{Genesis: history.Genesis, Profiles: image.SourceProfiles()}
	store, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	domain := protocol.BlockIDDomain(image.ConsensusProfile().BlockDomain)
	first, err := protocol.DecodeRecord(history.Steps[0].Record)
	if err != nil {
		t.Fatal(err)
	}
	parent := first.Open.Parent
	for _, end := range []uint64{1, 2, 5} {
		p, err := store.Collect(t.Context(), parent, da.SettlementTarget{Profile: crypto.Keccak256Hash([]byte("profile"))}, domain, da.CollectionPolicy{Through: 5, MaxWait: time.Minute, Compress: false}, func(_ context.Context, h uint64) ([]byte, error) { return history.Steps[h-1].Record, nil }, image.ProfilesAt)
		if err != nil {
			t.Fatal(err)
		}
		if p.Manifest.EndHeight != end {
			t.Fatal("profile boundary", p.Manifest)
		}
		_, o, err := rangeOpenings(store, p, crypto.Keccak256Hash([]byte("instance")))
		if err != nil || len(o) != 1 {
			t.Fatal("opening", err)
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
		vector.Ranges = append(vector.Ranges, batch{raw, parent, o[0]})
	}
	body, err = json.MarshalIndent(vector, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, '\n')
	const path = "spec/testvectors/da/deferred-profiles.json"
	if os.Getenv("METIS_EXPORT_DEFERRED_VECTOR") == "1" {
		if err = os.WriteFile(path, body, 0644); err != nil {
			t.Fatal(err)
		}
	}
	expected, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(expected, body) {
		t.Fatal("deferred settlement vector differs", err)
	}
}
