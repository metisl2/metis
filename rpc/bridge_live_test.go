package rpc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	metisnode "github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
	"github.com/metisl2/metis/txpool"
)

type bridgeClock uint64

func (c *bridgeClock) Now() uint64 { return uint64(*c) }
func (c *bridgeClock) WaitUntil(ctx context.Context, when uint64) error {
	*c = bridgeClock(max(uint64(*c), when))
	return ctx.Err()
}

// TestBridgeLiveStep appends a signed record to the shared development archive.
// The CLI reads historical state from the same RPC exposed to ordinary wallets.
func TestBridgeLiveStep(t *testing.T) {
	if os.Getenv("METIS_BRIDGE_STEP") == "asset-retire" {
		if !t.Run("governance", runBridgeLiveStep) {
			return
		}
		t.Setenv("METIS_BRIDGE_STEP", "asset-retirement-delivery")
	}
	runBridgeLiveStep(t)
}

func runBridgeLiveStep(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_RUN")
	if work == "" {
		t.Skip("requires deployed bridge and live reference nodes")
	}
	image, err := genesis.BuildApproved(filepath.Join(work, "source"), "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(work, "producer")
	if _, statErr := os.Stat(filepath.Join(dir, "genesis")); os.IsNotExist(statErr) {
		if err = image.Install(dir); err != nil {
			t.Fatal(err)
		}
	}
	n, err := metisnode.OpenNode(dir, image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	if file := os.Getenv("METIS_BRIDGE_SOURCE"); file != "" {
		h, err := jsonfile.Read[l1source.History](file)
		if err != nil {
			t.Fatal(err)
		}
		if err = n.StageHistory(&h); err != nil {
			t.Fatal(err)
		}
	}
	val, seq, err := l1source.ReadReferences(filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	open := func(id byte, reference l1source.Reference) *rolesigner.Signer {
		key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{id}, 32))
		if err != nil {
			t.Fatal(err)
		}
		signer, err := testkeys.Open(filepath.Join(work, "signer-"+strconv.Itoa(int(id))), key, reference)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = signer.Close() })
		return signer
	}
	parent := n.Head()
	clock := bridgeClock(max(parent.Time+1, uint64(time.Now().Unix())))
	// The development manifest assigns fixture seed i+2 to sequencer i.
	const sequencerIndex = 0
	sequencer := open(sequencerIndex+2, seq)

	pool, err := txpool.New(n.InstalledView, new(uint64(0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	rpc, err := metisrpc.NewServer(n.InstalledView, pool, &clock)
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Stop()
	server := httptest.NewServer(rpc)
	defer server.Close()
	action := os.Getenv("METIS_BRIDGE_STEP")
	var txs [][]byte
	if action == "deliver-l2" || action == "asset-deliver-l2" || action == "asset-retirement-delivery" {
		txs = executorDelivery(t, work, server.URL, n, image, pool, seq)
	} else if action != "" && action != "invalid-candidate" {
		resumeRegistration := action == "asset-register" && os.Getenv("METIS_BRIDGE_ASSET") == "asset"
		if resumeRegistration {
			t.Setenv("METIS_BRIDGE_CEREMONY", action)
		}
		prepare := func() []byte {
			cmd := exec.CommandContext(t.Context(), "node", "tools/bridge/live-step.mjs", work, server.URL, action)
			cmd.Dir = ".."
			cmd.Stderr = os.Stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
		out := prepare()
		if resumeRegistration {
			// Both registrations reached L1. Restart before committing the L2 signature list.
			registrations := func() [2]common.Hash {
				var hashes [2]common.Hash
				for i := range hashes {
					raw, err := os.ReadFile(filepath.Join(work, action+"."+strconv.Itoa(i)+".tx"))
					if err != nil {
						t.Fatal(err)
					}
					hashes[i] = crypto.Keccak256Hash(common.FromHex(string(raw)))
				}
				return hashes
			}
			before := registrations()
			restarted := prepare()
			if registrations() != before || !bytes.Equal(out, restarted) {
				t.Fatal("restarted registration changed confirmed Ethereum transactions or Metis signatures")
			}
			t.Log("reused confirmed registrations", before)
			out = restarted
		}
		var signed []hexutil.Bytes
		if err = json.Unmarshal(out, &signed); err != nil {
			t.Fatal(err)
		}
		if (action == "asset-release" || action == "asset-audit" || action == "static-history-audit") && len(signed) == 0 {
			return // The final proof pays on Ethereum. Preserve its finalized Metis anchor.
		}
		for _, tx := range signed {
			txs = append(txs, tx)
		}
	}
	proposal := consensus.Offer{Index: sequencerIndex, Signer: sequencer, Input: protocol.Quote{BidGwei: 1, Transactions: txs}}
	if action == "invalid-candidate" {
		// Keep the regular producer available for the first native suffix block.
		const index = 1
		bidder := open(index+2, seq)
		original, err := protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{{}}})
		if err != nil {
			t.Fatal(err)
		}
		d := protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, original)
		proposal = consensus.Offer{Index: index, Submit: func(ctx context.Context, o protocol.Open, _ protocol.NativeSignature) (protocol.SignedBid, error) {
			id, err := o.AuctionID()
			if err != nil {
				return protocol.SignedBid{}, err
			}
			plan, err := n.PublicPlan(o.PublicationPlan)
			if err != nil {
				return protocol.SignedBid{}, err
			}
			bid := protocol.Bid{AuctionID: id, SequencerIndex: index, SequencerKeyID: bidder.Key().ID(protocol.NetworkInstanceID(image.NetworkInstanceID())), Amount: 1, Payload: protocol.PayloadCommitment(protocol.Hash(id), d, nil)}
			sig, err := bidder.SignBid(ctx, &o, plan, &bid, original, &clock)
			return protocol.SignedBid{Bid: bid, Descriptor: d, Signature: sig}, err
		}, Deliver: func(context.Context, protocol.SignedSelection, protocol.DeliveryRecovery) (consensus.Delivery, error) {
			return consensus.Delivery{OriginalInput: original}, nil
		}}
	}
	if action == "audit" {
		proposal.Deliver = func(ctx context.Context, selection protocol.SignedSelection, d protocol.DeliveryRecovery) (consensus.Delivery, error) {
			deadline := selection.Selection.RevealDeadline
			if d.Notice != nil {
				deadline = d.Notice.Notice.RevealDeadline
			}
			return consensus.Delivery{WindowClosed: true}, clock.WaitUntil(ctx, deadline)
		}
	}
	raw, err := n.ProduceBlock(t.Context(), &clock, open(1, val), metisnode.Production{Offers: []consensus.Offer{proposal}})
	if err != nil {
		t.Fatal(err)
	}
	if err = n.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	if action == "deliver-l2" || action == "asset-deliver-l2" || action == "asset-retirement-delivery" {
		checkExecutorDelivery(t, work, server.URL)
	}
	a, err := n.ExportArchive(t.Context(), n.Head().H)
	if err != nil {
		t.Fatal(err)
	}
	if action == "audit" || action == "invalid-candidate" {
		if len(a.Header) != 0 || a.Head.E != parent.E || a.Head.ExecutionHash != parent.ExecutionHash || a.Head.ExecutionRoot != parent.ExecutionRoot {
			t.Fatal("CL-only result changed execution anchor")
		}
		if action == "invalid-candidate" {
			r, err := protocol.DecodeRecord(a.Record)
			if err != nil || r.Decision.Predicate != protocol.InvalidTransactionPredicate {
				t.Fatal("expected invalid transaction", err)
			}
		}
	} else {
		if len(a.Header) == 0 {
			t.Fatal("expected NORMAL")
		}
		receipts, err := n.ExecutionChain().BlockFeeReceipts(n.CurrentHeader())
		if err != nil || len(receipts) != len(txs) {
			t.Fatal("missing ordinary transactions", err)
		}
		if action == "deliver-l2" || action == "asset-deliver-l2" || action == "asset-retirement-delivery" {
			worker := 0
			if os.Getenv("METIS_BRIDGE_MIXED") == "1" {
				if len(receipts) != 3 {
					t.Fatal("expected public delivery, worker batch and duplicate")
				}
				public := receipts[2]
				if action == "asset-deliver-l2" {
					worker, public = 1, receipts[0]
				}
				if public.From == receipts[worker].From || public.TotalNetworkFee.Cmp(public.DAFee) <= 0 {
					t.Fatal("expected a distinct payer with execution and DA fees")
				}
				client, err := ethclient.DialContext(t.Context(), server.URL)
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				before, err := client.BalanceAtHash(t.Context(), public.From, parent.ExecutionHash)
				if err != nil {
					t.Fatal(err)
				}
				after, err := client.BalanceAtHash(t.Context(), public.From, a.Head.ExecutionHash)
				if err != nil || new(big.Int).Sub(before, after).Cmp(public.TotalNetworkFee) != 0 {
					t.Fatal("public sender balance does not reflect receipt costs", err)
				}
			} else if len(receipts) != 2 {
				t.Fatal("expected original and duplicate delivery")
			}
			for _, duplicate := range receipts[worker+1:] {
				if len(duplicate.Receipt.Logs) != 0 {
					t.Fatal("duplicate delivery emitted a second effect")
				}
			}
		}
		for i, priced := range receipts {
			r := priced.Receipt
			if r.Status != types.ReceiptStatusSuccessful || r.TxHash != crypto.Keccak256Hash(txs[i]) || priced.DAFee.Sign() <= 0 {
				t.Fatalf("missing successful priced receipt for %s", r.TxHash)
			}
		}
		if len(receipts) > 0 {
			data, err := json.Marshal(receipts)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(work, action+".receipts.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	base := filepath.Join(work, "history", strconv.FormatUint(n.Head().H, 10))
	families := a.Requests
	requests := make([]hexutil.Bytes, len(families))
	for i := range families {
		requests[i] = families[i]
	}
	opening, err := json.Marshal(requests)
	if err != nil {
		t.Fatal(err)
	}
	for suffix, data := range map[string][]byte{".requests.json": opening, ".ssz": a.Record, ".witness.rlp": a.Witness, ".history.json": a.Source, ".header.rlp": a.Header, ".bal.rlp": a.BAL} {
		if len(data) != 0 {
			if err = os.WriteFile(base+suffix, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	head, err := json.Marshal(n.Head())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(work, "head.json"), head, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestBridgePenaltyContinuation(t *testing.T) {
	work := os.Getenv("METIS_BRIDGE_PENALTY")
	if work == "" {
		t.Skip("requires the bridge-penalty settlement fixture")
	}
	img, err := genesis.BuildApproved(filepath.Join(work, "source"), "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	open := func(dir string) *metisnode.Node {
		n, err := metisnode.OpenNode(dir, img)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := n.Close(); err != nil {
				t.Error(err)
			}
		})
		return n
	}
	base, err := storage.ReplayGeneration(filepath.Join(work, "da-recovered"))
	if err != nil || base == "" {
		t.Fatal("missing finalized generation", err)
	}
	copyDir := t.TempDir()
	if err := os.CopyFS(copyDir, os.DirFS(base)); err != nil {
		t.Fatal(err)
	}
	recovered, control := open(copyDir), open(filepath.Join(work, "producer"))
	parent, tip := recovered.Head(), control.Head()
	r, err := recovered.Records().InstalledReplay(parent.H)
	if _, ok := r.Native(); err != nil || ok || r.Public().Body().Decision().Predicate != protocol.InvalidTransactionPredicate || tip.H != parent.H+1 {
		t.Fatal("expected a public-only penalty and one native successor", err)
	}
	box, err := recovered.InstalledOutbox(parent)
	if err != nil || !box.Present || box.Count != 0 {
		t.Fatal("wrong starting Outbox", box, err)
	}
	if err := recovered.ReplayDirectory(t.Context(), filepath.Join(work, "history"), tip.H, nil); err != nil || recovered.Head() != tip {
		t.Fatal("native suffix differs", err)
	}
	domain, capacity, ok := img.OutboxProfile()
	if !ok {
		t.Fatal("missing Outbox profile")
	}
	message := func(n *metisnode.Node) (bridge.Commitments, protocol.OutboxCheckpoint) {
		receipts, err := n.ExecutionChain().BlockFeeReceipts(n.CurrentHeader())
		if err != nil || len(receipts) != 1 || receipts[0].Receipt.Status != types.ReceiptStatusSuccessful {
			t.Fatal("missing successful send", err)
		}
		tree, err := imt.NewEpoch(capacity)
		if err != nil {
			t.Fatal(err)
		}
		var appended bridge.Commitments
		for _, log := range receipts[0].Receipt.Logs {
			if log.Address != img.FrozenExecution().Outbox || len(log.Topics) == 0 || log.Topics[0] != bridge.MessageAppendedID {
				continue
			}
			env, ids, _, err := bridge.DecodeAppendLog(domain, log.Topics, log.Data)
			if err != nil || env.SourceNonce != 0 {
				t.Fatal("first outbound message", err)
			}
			if err := tree.Append(ids.Leaf); err != nil {
				t.Fatal(err)
			}
			appended = ids
		}
		box, err := n.InstalledOutbox(tip)
		if err != nil || !box.Present || box.Count != 1 || box.Root != tree.Root() || appended.Leaf == (common.Hash{}) {
			t.Fatal("Outbox differs from receipt", box, err)
		}
		return appended, box
	}
	got, gotBox := message(recovered)
	want, wantBox := message(control)
	if got != want || gotBox != wantBox {
		t.Fatal("outbound message differs from native chain")
	}
	t.Logf("penalty H%d, native H%d/E%d, message leaf %s, Outbox root %s count %d", parent.H, tip.H, tip.E, got.Leaf, gotBox.Root, gotBox.Count)
}

func TestBridgeSnapshotContinuation(t *testing.T) {
	dir := os.Getenv("METIS_BRIDGE_SNAPSHOT")
	if dir == "" {
		t.Skip("requires installed bridge snapshot")
	}
	work := os.Getenv("METIS_BRIDGE_RUN")
	img, err := genesis.BuildApproved(filepath.Join(work, "source"), "../contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	n, err := metisnode.OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	raw, err := n.InstalledView().ExecutionRequests(n.Head().ExecutionHash)
	if err != nil {
		t.Fatal(err)
	}
	box, err := protocol.OutboxFromRequests(raw, img.FrozenExecution().OutboxDomain)
	wantCount := uint64(1)
	switch os.Getenv("METIS_BRIDGE_ANCHOR") {
	case "asset-return":
		wantCount = 3 // Mapping v2 opens the next epoch after two v1 burns.
	case "asset-minted", "empty":
		wantCount = 0 // Asset or Generic sending enabled before the first outbound message.
	}
	if err != nil || !box.Present || box.Count != wantCount {
		t.Fatalf("installed Outbox %+v: %v", box, err)
	}
	tip, err := jsonfile.Read[protocol.Head](filepath.Join(work, "head.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = n.ReplayDirectory(t.Context(), filepath.Join(work, "history"), tip.H, nil); err != nil || n.Head() != tip {
		t.Fatal("post-snapshot replay", err)
	}
	proof, err := jsonfile.Read[publication.Settlement](filepath.Join(work, "bridge-replay-publication.json"))
	if err != nil {
		t.Fatal(err)
	}
	if proof.Accepted.BlockAnchor != tip.BlockAnchor() {
		t.Fatal("independent DA replay differs from the installed tip")
	}
	route, err := jsonfile.Read[struct{ Network, Instance common.Hash }](filepath.Join(work, "route.json"))
	if err != nil {
		t.Fatal(err)
	}
	offline := protocol.SettlementFacts{
		Network: route.Network, Instance: route.Instance, Genesis: n.Records().GenesisHead().BlockID,
		Finalized: new(tip.BlockAnchor()), FinalizedID: proof.AcceptedID,
		FinalizedRecords: []protocol.FinalizedRange{{Head: tip.BlockAnchor(), ID: proof.AcceptedID, BatchCommitment: proof.Accepted.BatchCommitment, Outbox: &proof.Accepted.Outbox}},
	}

	if err := n.PublishSettlement(offline); err != nil {
		t.Fatal(err)
	}
	view, err := n.SettlementView()
	if err != nil || view.Finalized == nil || *view.Finalized != tip || view.Safe != nil {
		t.Fatal("post-snapshot settlement view", err)
	}
}
