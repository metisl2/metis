package executorrun

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/executor/indexer"
	"github.com/metisl2/metis/executor/publication"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

// The live reference can temporarily lack quorum even after registration.
// Retry the same frozen evidence until the route can actually evaluate it.
func waitForFrozenRoute(ctx context.Context, check publication.RouteCheck, f publication.FrozenEvidence) (*publication.Retirement, error) {
	ctx, cancel := context.WithTimeout(ctx, registrationWait)
	defer cancel()
	for {
		fact, err := check(ctx, f)
		if fact != nil || !errors.Is(err, l1source.ErrReferencePending) {
			return fact, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), err)
		case <-time.After(2 * time.Second):
		}
	}
}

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
	if fact, err := waitForFrozenRoute(t.Context(), check, f); fact != nil || err != nil {
		t.Fatal(fact, err)
	}
	proofOffset := binary.BigEndian.Uint64(f.Finality[88:96])
	f.Finality[proofOffset+32] ^= 1
	if fact, err := waitForFrozenRoute(t.Context(), check, f); fact != nil || err == nil || !strings.Contains(err.Error(), "exact frozen proof not usable") {
		t.Fatal("unavailable proof must remain retryable", fact, err)
	}
}
