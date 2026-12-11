package node

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/storage"
)

// A height whose stored native state does not open the published source leaf,
// as a node stored it before ReplayParent existed, still serves the opening:
// the ledger replay rebuilds the tree.
func TestReplayParentBeforeStoredOpening(t *testing.T) {
	t.Parallel()
	const last = 5
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	n := installed(t, t.TempDir(), image)
	defer func() { _ = n.Close() }()
	if err := n.ReplayDirectory(t.Context(), dir, last, nil); err != nil {
		t.Fatal(err)
	}
	network := protocol.NetworkInstanceID(image.ConsensusProfile().Instance)
	opens := func(head protocol.Head, f state.Frontier) bool {
		_, err := state.OpenFrontier(network, state.ConsensusStateRoot(head.ConsensusRoot), f)
		return err == nil && len(f.Leaves) == 1
	}

	// Store the historical states again as they were stored before: the
	// member table and configuration only.
	view := n.InstalledView()
	heads := map[uint64]protocol.Head{}
	for h := uint64(1); h < last; h++ {
		head, err := view.InstalledHeadAt(h)
		if err != nil {
			t.Fatal(err)
		}
		heads[h] = head
		native, err := n.History().NativeAtHead(head)
		if err != nil {
			t.Fatal(err)
		}
		if !opens(head, native.Tree.OpenTyped(genesis.SourceAnchorNamespace, nil)) {
			t.Fatalf("height %d: the stored state does not open the source leaf", h)
		}
		values, err := consensus.NativeValues(native)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := native.SnapshotProof(nil)
		if err != nil {
			t.Fatal(err)
		}
		data, err := rlp.EncodeToBytes(nativeSnapshot{values, proof})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.stateDB.Put(storage.NativeSnapshotKey(common.Hash(native.Tree.Root())), data); err != nil {
			t.Fatal(err)
		}
		old, err := n.History().NativeAtHead(head)
		if err != nil {
			t.Fatal(err)
		}
		if common.Hash(old.Tree.Root()) != head.ConsensusRoot {
			t.Fatalf("height %d: the rewritten state has another root", h)
		}
		if opens(head, old.Tree.OpenTyped(genesis.SourceAnchorNamespace, nil)) {
			t.Fatalf("height %d: the rewritten state still opens the source leaf", h)
		}
	}

	for h, head := range heads {
		resume, err := n.InstalledView().ReplayParent(t.Context(), h)
		if err != nil {
			t.Fatalf("height %d: %v", h, err)
		}
		var frontier state.Frontier
		if err := rlp.DecodeBytes(resume.SourceFrontier, &frontier); err != nil {
			t.Fatal(err)
		}
		if !opens(head, frontier) {
			t.Fatalf("height %d: the frontier does not open under the consensus root", h)
		}
		in, err := n.InstalledView().ReplayInput(t.Context(), h)
		if err != nil {
			t.Fatal(err)
		}
		if frontier.Leaves[0].Hash != state.TypedLeaf(frontier.Leaves[0].Path, genesis.SourceAnchorNamespace, protocol.Hash(in.Published.AnchorRoot)) {
			t.Fatalf("height %d: the frontier opens another source", h)
		}
		if len(resume.OriginNodes) == 0 {
			t.Fatalf("height %d: no L1Origin nodes", h)
		}
	}
}

// A height installed from an authenticated replay record has no signed
// record: its replay input carries the unsigned record only, and its parent
// openings are served as for any other height.
func TestReplayInputWithoutSignedRecord(t *testing.T) {
	t.Parallel()
	dir := archivedSourceDirectory(t)
	image := testgenesis.ApprovedFrom(t, dir)
	n := installed(t, t.TempDir(), image)
	defer func() { _ = n.Close() }()
	src, err := jsonfile.Read[l1source.History](filepath.Join(dir, "1.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "1.ssz"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	input, err := record.ReplayInputs()
	if err != nil {
		t.Fatal(err)
	}
	if err := n.StageHistory(&src); err != nil {
		t.Fatal(err)
	}
	if err := n.ApplyAcceptedReplay(t.Context(), &input); err != nil {
		t.Fatal(err)
	}
	want, err := protocol.MarshalSSZ(&input)
	if err != nil {
		t.Fatal(err)
	}
	in, err := n.InstalledView().ReplayInput(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if in.Record != nil || !bytes.Equal(in.Replay, want) || in.Head != n.Head() {
		t.Fatal("replay input differs from the accepted replay record")
	}
	parent, err := n.InstalledView().ReplayParent(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	header, err := protocol.MarshalSSZ(&input.Header)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(parent.Header, header) || len(parent.ExecutionHeader) == 0 {
		t.Fatal("parent openings differ from the accepted replay record")
	}
}
