package node

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/state"
)

func TestRequestPhaseAtHeight(t *testing.T) {
	t.Parallel()
	m, err := genesis.ReadManifest("../spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	m.MinBondGwei, m.MaxBondGwei, m.Economics.SlashBPS = 21000, 30000, 1
	m.Sequencers[1].BondGwei += 10
	m.LiquidGwei -= 10
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	img := testgenesis.FreshPackage(t, file)
	f := newRequestNodes(t, img)
	client := f.rpcClient()
	var code rpc.Error
	var raw json.RawMessage
	if err := client.CallContext(t.Context(), &raw, "metis_getKeyUsage", common.Hash{}); !errors.As(err, &code) || code.ErrorCode() != -32602 {
		t.Fatal("zero KeyID must be invalid params", err)
	}
	if err := client.CallContext(t.Context(), &raw, "metis_getBeneficiaryReward"); !errors.As(err, &code) || code.ErrorCode() != -32601 {
		t.Fatal("obsolete reward method is registered", err)
	}
	// The first slash makes 0 removable. The same NORMAL admits the
	// Owner's deposit into the unexported tail and then removes the member.
	f.outcome(protocol.InvalidPayload, 0, f.seq)
	hub := f.n.frozen.Hub
	txs := [][]byte{f.tx(3, m.HubOwner, 80_000_000, "")}
	for range protocol.MaxRequestPrefix - 1 {
		txs = append(txs, f.tx(4, hub, 0, "proposeAuctionParameters", hubAuctionParameters{21000, 200, 1, 30000, 2000}))
	}
	txs = append(txs, f.tx(4, hub, 0, "forceRemoveSequencer", uint64(0)), f.tx(3, hub, 3, "topUpBid", uint64(0)))
	txs = append(txs, f.createSequencer(40, 10, 100)...)
	txs = append(txs, f.fundRewards(1, 2, 80_000_000)...)
	normal := func(txs ...[]byte) {
		f.block(consensus.Offer{Index: 1, Signer: f.other, Input: protocol.Quote{BidGwei: 1, Transactions: txs}})
	}
	normal(txs...)
	if requestAt(t, f.replica.native, 16).Status != state.Accepted {
		t.Fatal("removal refused")
	}
	for _, h := range []uint64{2, 3} {
		if h == 3 {
			f.outcome(protocol.NoReveal, 1, f.other)
		}
		db := f.el()
		if identity, last, err := execution.ReadHubIdentity(db, hub, 0); err != nil || !identity.Exiting || identity.Owner != m.Sequencers[0].Owner || last != 17 {
			t.Fatal("exiting member lost queued request slot", h, err)
		}
		if err := execution.AuditHub(db, f.replica.frozen, f.replica.native, h, f.replica.CurrentHeader().Time); err != nil {
			t.Fatal(err)
		}
	}
	f.clock += testClock(f.n.native.JailSeconds + 1)
	normal()
	normal(f.tx(3, f.n.frozen.Escrow, 0, "claimRefund", uint64(18)), f.tx(3, f.n.frozen.Escrow, 0, "claimKeyRevealFeeRefund", uint64(18)))
	check := func(client *rpc.Client) {
		t.Helper()
		for height := uint64(0); height <= 5; height++ {
			var config metisrpc.NativeConfig
			h := hexutil.Uint64(height)
			if err := client.CallContext(t.Context(), &config, "metis_getNativeConfig", h); err != nil {
				t.Fatal(height, err)
			}
			if config.Head.H != height || config.MaxSequencers != 64 || config.LastSequencerIndex == nil || *config.LastSequencerIndex != 1 || config.MinBondGwei != 21000 ||
				(height == 0) != (config.ActiveSequencerIndices == nil) ||
				(height > 0 && (config.AuctionID == nil || config.AuctionHeight == nil || *config.AuctionHeight != h || config.OpenTime == nil)) {
				t.Fatal("inconsistent native config", height, config)
			}
			if height == 1 && !slices.Equal(config.ActiveSequencerIndices, []hexutil.Uint64{0, 1}) || height == 2 && !slices.Equal(config.ActiveSequencerIndices, []hexutil.Uint64{1}) {
				t.Fatal("active set must use the parent of this signed Open", height, config.ActiveSequencerIndices)
			}
			var member *metisrpc.Sequencer
			wantBalance := hexutil.Uint64(19999)
			if height == 0 {
				wantBalance = 20000
			}
			if err := client.CallContext(t.Context(), &member, "metis_getSequencer", "0x0", h); err != nil || member == nil || member.SequencerIndex != 0 || member.Registered != (height < 2) || member.Exiting != (height >= 2) || member.BidBalanceGwei != wantBalance {
				t.Fatal("member zero", height, err)
			}
			for i, kind := range []uint8{protocol.TopUpBid, protocol.CreateSequencer, protocol.FundRewards} {
				sequence := hexutil.Uint64(17 + i)
				var item *metisrpc.Request
				if err := client.CallContext(t.Context(), &item, "metis_getRequest", sequence, h); err != nil {
					t.Fatal(height, sequence, err)
				}
				if height < 2 {
					if item != nil {
						t.Fatal("future allocation", height, sequence)
					}
					continue
				}
				if item == nil || item.Head != config.Head || item.Kind != hexutil.Uint64(kind) || item.DepositStatus == nil || item.ID != (protocol.HubRequest{Instance: m.Instance, Sequence: uint64(sequence)}).ID(hub) {
					t.Fatal("request identity", height, sequence, item)
				}
				if height < 4 {
					if item.Phase != "queued" || item.RejectionReason != nil || item.Original == nil || item.Original.EnqueuedExecutionTime == 0 || item.Original.EnqueuedHeight != 2 || *item.DepositStatus != []hexutil.Uint64{5, 1, 1}[i] {
						t.Fatal("preserved tail", height, sequence, item)
					}
					continue
				}
				statuses := []hexutil.Uint64{hexutil.Uint64(execution.DepositRefunded), hexutil.Uint64(execution.DepositRefundable), hexutil.Uint64(execution.DepositAccepted)}
				if height == 5 {
					statuses[1] = hexutil.Uint64(execution.DepositRefunded)
				}
				if item.Phase != "consumed" || item.RejectionReason == nil || *item.RejectionReason != []string{"NONE", "BOND_BELOW_MINIMUM", "NONE"}[i] || item.Status != []hexutil.Uint64{1, 1, 2}[i] || *item.DepositStatus != statuses[i] {
					t.Fatal("consumed disposition", height, sequence, item)
				}
			}
		}
	}
	check(client)
	dir := t.TempDir()
	copy := installed(t, dir, img)
	metrics, err := telemetry.New(t.Context(), telemetry.Config{}, "observer", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	for i, step := range f.steps {
		if err := copy.Import(metrics.Context(t.Context()), step.Record); err != nil {
			t.Fatal(err)
		}
		if testutil.ToFloat64(metrics.KeyRefunds.WithLabelValues("refundable")) != []float64{0, 0, 0, 1, 1}[i] ||
			testutil.ToFloat64(metrics.KeyRefunds.WithLabelValues("claimed")) != []float64{0, 0, 0, 0, 1}[i] ||
			testutil.ToFloat64(metrics.KeyRejections.WithLabelValues("BOND_BELOW_MINIMUM")) != []float64{0, 0, 0, 1, 1}[i] {
			t.Fatal("incorrect refund or rejection metrics", i+1)
		}
	}
	if err := copy.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenNode(dir, img)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	check((&requestHistory{t: t, replica: reopened}).rpcClient())
}
