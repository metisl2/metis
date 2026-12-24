package bridgeview

import (
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol/bridge"
)

// Compare the browser's decoded MessageAppended and MessageExecuted receipts
// with historical Dispatcher reads while the persistent devnet is online.
func TestBrowserMessageStatus(t *testing.T) {
	work := os.Getenv("METIS_BROWSER_RUN")
	if work == "" {
		t.Skip("requires a live browser deployment")
	}
	type network struct {
		RPC        string
		Dispatcher common.Address
		Instance   struct{ ID common.Hash }
	}
	cfg, err := jsonfile.Read[struct{ Pairs []struct{ L1, L2 network } }](filepath.Join(work, "site/bridge-config.json"))
	if err != nil || len(cfg.Pairs) != 1 {
		t.Fatal("expected one browser pair", err)
	}
	worker, err := jsonfile.Read[struct{ Source bridge.SourceDomain }](filepath.Join(work, "worker.json"))
	if err != nil {
		t.Fatal(err)
	}
	run, err := jsonfile.Read[struct {
		Messages []struct {
			Direction                string
			Envelope                 hexutil.Bytes
			MessageID, TargetReceipt common.Hash
			Status                   bridge.MessageStatus
		}
		Observations []struct {
			MessageID, TargetBlock common.Hash
			Status                 bridge.MessageStatus
			Stage                  string
		}
		Operations []struct {
			Method                 string
			MessageID, Hash, Block common.Hash
			Enabled                bool
		}
	}](filepath.Join(work, "browser-transactions.json"))
	if err != nil || len(run.Messages) != 9 {
		t.Fatal("missing browser messages", err)
	}
	ctx := t.Context()
	connect := func(net network) DispatcherView {
		client, err := ethclient.DialContext(ctx, net.RPC)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		return DispatcherView{Client: client, Dispatcher: net.Dispatcher}
	}
	pair := cfg.Pairs[0]
	ethereum, metis := connect(pair.L1), connect(pair.L2)
	controls, observations := 0, 0
	for _, m := range run.Messages {
		src, dst := worker.Source, metis
		if m.Direction == "m2e" {
			src.SourceChainId, src.TargetChainId = src.TargetChainId, src.SourceChainId
			src.SourceNetworkInstanceId, src.TargetNetworkInstanceId = src.TargetNetworkInstanceId, src.SourceNetworkInstanceId
			src.Direction, src.OutboxInstanceId = bridge.MetisToEthereum, pair.L2.Instance.ID
			dst = ethereum
		}
		msg, _, err := bridge.DecodeMessage(src, m.Envelope)
		if err != nil || msg.ID != m.MessageID {
			t.Fatal("source envelope mismatch", m.MessageID, err)
		}
		check := func(block common.Hash, want bridge.MessageStatus) DeliveryState {
			t.Helper()
			dst.Block = block
			state, err := dst.Delivery(ctx, msg)
			if err != nil || state.Status != want || state.Retirement {
				t.Fatal(msg.ID, block, want, state, err)
			}
			slot := bridge.MessageStatusSlot(msg.ID)
			word, err := dst.Client.StorageAtHash(ctx, dst.Dispatcher, slot, block)
			if err != nil || len(word) != 32 || new(big.Int).SetBytes(word).Cmp(big.NewInt(int64(want))) != 0 {
				t.Fatalf("storage %s = %x: %v", slot, word, err)
			}
			t.Logf("%s nonce=%d id=%s block=%s slot=%s status=%d", m.Direction, msg.SourceNonce, msg.ID, block, slot, state.Status)
			return state
		}
		for _, observation := range run.Observations {
			if observation.MessageID != msg.ID {
				continue
			}
			state := check(observation.TargetBlock, observation.Status)
			if state.Paused != (observation.Stage == "delivery-paused") {
				t.Fatal(msg.ID, observation.Stage, state)
			}
			observations++
		}
		for _, op := range run.Operations {
			if op.Method == "setMessageDisabled" && op.MessageID == msg.ID {
				want := bridge.StatusNone
				if op.Enabled {
					want = bridge.StatusDisabled
				}
				// The first Ethereum inclusion recorded by the browser may have
				// been replaced. Resolve the original transaction on the canonical chain.
				r, err := dst.Client.TransactionReceipt(ctx, op.Hash)
				if err != nil || r.Status != 1 || r.TxHash != op.Hash {
					t.Fatal("missing control receipt", op.Hash, err)
				}
				if r.BlockHash != op.Block {
					if m.Direction != "m2e" {
						t.Fatal("Metis control block changed", op.Hash)
					}
					final, err := dst.Client.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
					if err != nil || final.Number.Cmp(r.BlockNumber) < 0 {
						t.Fatal("Ethereum control reinclusion not finalized", op.Hash, err)
					}
				}
				header, err := dst.Client.HeaderByNumber(ctx, r.BlockNumber)
				if err != nil || header.Hash() != r.BlockHash {
					t.Fatal("noncanonical control block", op.Hash, err)
				}
				check(r.BlockHash, want)
				controls++
			}
		}
		r, err := dst.Client.TransactionReceipt(ctx, m.TargetReceipt)
		if err != nil || r.Status != 1 || !m.Status.IsTerminal() {
			t.Fatal("missing execution", m.MessageID, err)
		}
		check(r.BlockHash, m.Status)
	}
	if observations != 6 {
		t.Fatal("expected one deposit and five withdrawal observations", observations)
	}
	if controls != 4 {
		t.Fatal("expected disable and release in each direction", controls)
	}
}
