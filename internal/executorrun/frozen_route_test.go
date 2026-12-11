package executorrun

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
)

func TestFrozenRouteAtFinalizedDeployment(t *testing.T) {
	work := os.Getenv("METIS_FROZEN_WORK")
	if work == "" {
		t.Skip("requires active signed Ethereum/Beacon deployment and staged RootRef")
	}
	work, err := filepath.Abs(work)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir("../..")
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), "contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	m, err := jsonfile.Read[publication.Manifest](filepath.Join(work, "static-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	read := func(key string) []byte {
		data, err := os.ReadFile(filepath.Join(work, "static-stage", key))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	f := publication.FrozenEvidence{Manifest: m, Root: read("v1/roots/" + m.RootIdentity.Hex() + "/root.bin"), Evidence: read("v1/root-evidence/" + m.RootIdentity.Hex() + "/" + m.Evidence.Hex() + ".bin")}
	f.Accepted = common.Hash(f.Evidence[32:64])
	f.Record = read("v1/accepted/" + f.Accepted.Hex() + "/record.bin")
	f.Finality = read("v1/finality/" + f.Accepted.Hex() + "/" + m.Evidence.Hex() + ".bin")
	d := readyEvidence{AcceptedID: f.Accepted, Checkpoint: common.Hash(f.Finality[:32]), Height: binary.BigEndian.Uint64(f.Evidence[24:32])}
	post, err := verifyDemandPostAnchor(work, image, d)
	if err != nil {
		t.Fatal(err)
	}
	f.Snapshot = indexer.Snapshot{Head: post.Head, Checkpoint: post.Outbox}
	check := frozenRoute(work, image)
	if fact, err := check(t.Context(), f); fact != nil || err != nil {
		t.Fatal(fact, err)
	}
	proofOffset := binary.BigEndian.Uint64(f.Finality[88:96])
	f.Finality[proofOffset+32] ^= 1
	if fact, err := check(t.Context(), f); fact != nil || err == nil || !strings.Contains(err.Error(), "exact frozen proof not usable") {
		t.Fatal("unavailable proof must remain retryable", fact, err)
	}
}
