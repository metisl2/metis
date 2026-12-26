package node

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testgenesis"
)

// TestPublishedOpenings extracts private Batch inputs from full native trees.
// In particular the CL-only transitions do not need to touch this leaf.
func TestPublishedOpenings(t *testing.T) {
	openings := make(map[common.Hash]genesis.PublishedOpening)
	capture := func(n *Node) {
		t.Helper()
		o, err := genesis.PublishedProof(&n.native.Tree, n.image.NetworkInstanceID(), n.source.parentRoot)
		if err != nil {
			t.Fatalf("H%d: %v", n.head.H, err)
		}
		if err = o.Verify(n.image.NetworkInstanceID(), n.head.ConsensusRoot); err != nil {
			t.Fatal(err)
		}
		if old, ok := openings[n.head.ConsensusRoot]; ok && (old.ParentPublishedAnchorRoot != o.ParentPublishedAnchorRoot || !bytes.Equal(old.Proof, o.Proof)) {
			t.Fatal("non-deterministic Published opening")
		}
		openings[n.head.ConsensusRoot] = o
	}
	for _, history := range []struct {
		name string
		end  uint64
	}{{"consensus", 5}, {"normal", 100}, {"source", 5}, {"gloas", 5}} {
		dir := t.TempDir()
		testarchive.Extract(t, "../spec/testvectors/"+history.name+"-history.tar.gz", dir)
		n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
		for h := uint64(1); h <= history.end; h++ {
			capture(n)
			if err := n.ReplayDirectory(t.Context(), dir, h, nil); err != nil {
				t.Fatal(history.name, err)
			}
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"history", "history-256", "maximum-recovery-history"} {
		dir := t.TempDir()
		testarchive.Extract(t, "../spec/testvectors/settlement-capacity/"+name+".tar.gz", dir)
		network := filepath.Join(dir, "source")
		_, err := genesis.Generate(network, "../contracts/out")
		if err != nil {
			t.Fatal(err)
		}
		n := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, network))
		capture(n)
		if name == "maximum-recovery-history" {
			steps := testarchive.Records(t, filepath.Join(dir, "maximum.json"))
			for _, raw := range steps[:len(steps)-1] {
				if err := n.Import(t.Context(), raw); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			v, err := jsonfile.Read[struct {
				Prepared []struct{ Parent struct{ H uint64 } }
			}](filepath.Join(dir, "capacity.inputs.json"))
			if err != nil {
				t.Fatal(err)
			}
			// The codec benchmark can split the 256-Blob sample at any
			// height. Authenticate each possible Batch parent independently.
			end := v.Prepared[1].Parent.H
			for h := uint64(1); h <= end; h++ {
				if err := n.ReplayDirectory(t.Context(), filepath.Join(dir, "history"), h, nil); err != nil {
					t.Fatal(err)
				}
				if name == "history-256" && h < end {
					capture(n)
				}
			}
		}
		capture(n)
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/da/accepted-genesis.tar.gz", dir)
	accepted := installed(t, t.TempDir(), testgenesis.ApprovedFrom(t, dir))
	capture(accepted)
	if err := accepted.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"requests/TestRejectedKeyRevealReplay", "requests/TestMaximumEvidenceRecord", "requests/TestMaximumRecoveryRecords", "requests/TestHubBacklogAcrossConsensusOnlyResults", "production/reentry"} {
		v, err := jsonfile.Read[struct {
			Manifest json.RawMessage
			Steps    []struct{ Record hexutil.Bytes }
		}]("../spec/testvectors/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var img *genesis.Image
		if len(v.Manifest) != 0 {
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err = os.WriteFile(path, v.Manifest, 0600); err != nil {
				t.Fatal(err)
			}
			img = testgenesis.FreshPackage(t, path)
		} else {
			img = testgenesis.Approved(t)
		}
		n := installed(t, t.TempDir(), img)
		for i, step := range v.Steps {
			capture(n)
			if err := n.Import(t.Context(), step.Record); err != nil {
				t.Fatal(name, i, err)
			}
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
	}
	img := testgenesis.Approved(t)
	start := img.Execution.Timestamp
	img.Schedule = upgradeSchedule(t, start, start+10, start+25)
	f := newRequestNodes(t, img)
	checkHubBacklog(t, f)
	n := installed(t, t.TempDir(), img)
	defer func() { _ = n.Close() }()
	for _, step := range f.steps {
		capture(n)
		if err := n.Import(t.Context(), step.Record); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(openings)
	if err != nil {
		t.Fatal(err)
	}
	checkVector(t, "METIS_OPENINGS_EXPORT", "da", "published-openings.json", data)
}
