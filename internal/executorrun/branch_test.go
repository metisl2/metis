package executorrun

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"
)

// The execution fork selects the head explicitly. The live PoS gate exercises
// CL/EL head selection. Reopen the ledger after each branch transition.
func TestBranchDiscovery(t *testing.T) {
	raw := os.Getenv("METIS_BRANCH_STATE")
	if raw == "" {
		t.Skip("requires the asset-return execution fork")
	}
	var state struct {
		Work, RPC               string
		From, Tip, Height       uint64
		Digest, Original, Block common.Hash
		Manifest                publication.Manifest
		Repair                  bool
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	image, err := genesis.BuildApproved(filepath.Join(state.Work, "source"), "contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	el, err := ethclient.DialContext(ctx, state.RPC)
	if err != nil {
		t.Fatal(err)
	}
	defer el.Close()
	head, err := el.HeaderByNumber(ctx, nil)
	if err != nil || head.Hash() != state.Block {
		t.Fatal("fork moved", err)
	}
	route, _ := image.AcceptedRoute()
	cut := l1sync.CanonicalSettlement{AcceptedRoute: route, ExecutionHead: head, FromBlock: state.From}
	cut.Accepted, cut.AcceptedID, err = cut.Record(ctx, el, state.Tip)
	if err != nil {
		t.Fatal(err)
	}
	bucket := os.Getenv("M7_BUCKET")
	r := replicas{Region: "us-east-1", Endpoints: [2]string{os.Getenv("M7_ORIGIN"), os.Getenv("M7_MIRROR")}, Buckets: [2]string{bucket, bucket}}
	stores, db, err := r.open(ctx, os.Getenv("METIS_BRANCH_CHECK"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err = collectFirstProofs(ctx, cut, el, image, db, stores); err != nil {
		t.Fatal(err)
	}
	if err = reconcileLive(ctx, cut, el, db, stores); err != nil {
		t.Fatal(err)
	}
	idx, err := indexer.OpenReadOnly(filepath.Join(state.Work, "executor-db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	if state.Repair {
		if err = rebuildLedger(ctx, idx, db, stores, image, state.Work); err != nil {
			t.Fatal(err)
		}
	}
	if cut.AcceptedID == state.Original {
		task := publication.Task{Manifest: state.Manifest, Height: state.Height, Stage: filepath.Join(state.Work, "static-stage")}
		if err = publishLive(ctx, cut, task, el, image, idx, db, stores); err != nil {
			t.Fatal(err)
		}
	}
	binding, closer, err := db.Get([]byte("first/" + state.Manifest.RootIdentity.Hex()))
	if err == nil {
		defer func() { _ = closer.Close() }()
	}
	if state.Digest == (common.Hash{}) {
		if !errors.Is(err, pebble.ErrNotFound) {
			t.Fatal("orphaned first proof retained as current", err)
		}
	} else if err != nil || len(binding) != 64 || common.BytesToHash(binding[32:]) != state.Digest {
		t.Fatal("cache digest differs from retained first proof", err)
	}
}
