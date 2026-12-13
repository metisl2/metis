package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func TestNonzeroExecutionGenesis(t *testing.T) {
	t.Parallel()

	const g = 41
	manifest, err := jsonfile.Read[genesis.Manifest]("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	manifest.ExecutionGenesisHeight = g
	input, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, input, 0600); err != nil {
		t.Fatal(err)
	}
	img := testgenesis.FreshPackage(t, path)
	checkNonzeroLifecycle(t, img, "")
	checkNormalEnvironment(t, newRequestNodes(t, img))
}

func TestLegacyMigrationLifecycle(t *testing.T) {
	t.Parallel()

	img, network := testgenesis.Migrated(t)
	checkNonzeroLifecycle(t, img, network)
}

func checkNonzeroLifecycle(t *testing.T, img *genesis.Image, network string) {
	g := img.Execution.Number
	dir := t.TempDir()
	n := installed(t, dir, img)
	defer func() {
		if n != nil {
			if err := n.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	replica := installed(t, t.TempDir(), img)
	defer func() {
		if err := replica.Close(); err != nil {
			t.Error(err)
		}
	}()
	v, s := validatorSigner(t, t.TempDir(), 1), sequencerSigner(t, t.TempDir(), 2)
	t.Cleanup(func() {
		if err := errors.Join(v.Close(), s.Close()); err != nil {
			t.Error(err)
		}
	})
	clock := testClock(n.Head().Time)
	origin := n.CurrentHeader()
	if n.Head().H != 0 || n.Head().E != g || origin.Hash() != img.Commitments.ExecutionBlockHash || origin.MixDigest != (common.Hash{}) || n.GetHeaderByNumber(0) != nil || n.GetHeaderByNumber(g-1) != nil {
		t.Fatal("nonzero origin boundary")
	}
	n.StartLogIndex()
	for _, kind := range []protocol.CommitResult{protocol.Normal, protocol.NoReveal} {
		o := consensus.Offer{Index: 1, Signer: s, Input: workload(t, n)}
		if kind == protocol.NoReveal {
			o.Deliver = func(ctx context.Context, sel protocol.SignedSelection, _ protocol.DeliveryRecovery) (consensus.Delivery, error) {
				return consensus.Delivery{WindowClosed: true}, clock.WaitUntil(ctx, sel.Selection.RevealDeadline)
			}
		}
		raw, err := n.ProduceAuction(t.Context(), &clock, v, []consensus.Offer{o})
		if err != nil {
			t.Fatal(err)
		}
		if err = n.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		raw, wit, err := n.Export(n.Head().H)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = replica.VerifyWitness(t.Context(), raw, wit); err != nil {
			t.Fatal(err)
		}
		if err = replica.Import(t.Context(), raw); err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil || r.Header.Kind != uint8(kind) || n.Head() != replica.Head() || n.Head().E != g+1 {
			t.Fatalf("replay %v: %v", kind, err)
		}
	}
	requireLogIndex(t, n, g+1)
	head := n.Head()
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if network != "" {
		if err := os.RemoveAll(filepath.Join(network, "target-state")); err != nil {
			t.Fatal(err)
		}
		var err error
		img, err = genesis.BuildInstalled(network, "../contracts/out")
		if err != nil {
			t.Fatal(err)
		}
	}
	var err error
	n, err = OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	header := n.CurrentHeader()
	hashAt := core.GetHashFn(header, n)
	if n.Head() != head || header.MixDigest != (common.Hash{}) || header.ParentHash != origin.Hash() || hashAt(g) != origin.Hash() || hashAt(g-1) != (common.Hash{}) || n.GetHeaderByHash(origin.Hash()).Number.Uint64() != g {
		t.Fatal("restarted history boundary")
	}
	db, err := n.ExecutionChain().StateAt(header.Root, header.Number, header.Time)
	if err != nil {
		t.Fatal(err)
	}
	if network != "" {
		recipient := common.HexToAddress("0xe1AB8145F7E55DC933d51a18c793F901A3A0b276")
		claim, found, err := n.native.Tree.Get(state.RewardKey{Kind: state.ValidatorBidClaimable, Beneficiary: state.Address(recipient)})
		if err != nil || !found || claim.Total.CmpUint64(7) != 0 {
			t.Fatalf("historical validator claim differs: %v", err)
		}
		withdrawals := n.ExecutionChain().GetBlock(header.Hash(), g+1).Withdrawals()
		r, ok := n.native.Request(1)
		if len(withdrawals) != 1 || withdrawals[0].Address != recipient || withdrawals[0].Amount != 9 || !ok || r.Status != state.Paid || n.native.Custody.UnpaidPrincipalGwei != 4 {
			t.Fatal("frozen historical principal payment differs")
		}
		payer := common.HexToAddress("0x6813Eb9362372EEF6200f3b1dbC3f819671cBA69")
		if db.GetNonce(payer) != 4 {
			t.Fatal("reopened current payer state differs")
		}
		file := filepath.Join(network, "state-delta.json")
		if err := os.WriteFile(file, []byte("[]"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := genesis.BuildInstalled(network, "../contracts/out"); err == nil {
			t.Fatal("accepted corrupt migration receipt on restart")
		}
	}
	if db.GetState(params.HistoryStorageAddress, common.BigToHash(origin.Number)) != origin.Hash() || db.Error() != nil {
		t.Fatal("EIP-2935 origin is unavailable")
	}
}
