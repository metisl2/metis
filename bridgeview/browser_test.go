package bridgeview

import (
	"bytes"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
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
		RPC                string
		Dispatcher, Outbox common.Address
		Instance           struct{ ID common.Hash }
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
			Direction                                            string
			SourceNonce                                          uint64 `json:"sourceNonce,string"`
			Envelope                                             hexutil.Bytes
			MessageID, SourceReceipt, TargetReceipt, TargetBlock common.Hash
			Status                                               bridge.MessageStatus
		}
		Observations []struct {
			MessageID, TargetBlock common.Hash
			Status                 bridge.MessageStatus
			Stage                  string
		}
		Operations []struct {
			ChainID                uint64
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
	controls, observations, pending := 0, 0, 0
	for _, m := range run.Messages {
		src, dst := worker.Source, metis
		source := OutboxView{Client: ethereum.Client, Outbox: pair.L1.Outbox}
		if m.Direction == "m2e" {
			src.SourceChainId, src.TargetChainId = src.TargetChainId, src.SourceChainId
			src.SourceNetworkInstanceId, src.TargetNetworkInstanceId = src.TargetNetworkInstanceId, src.SourceNetworkInstanceId
			src.Direction, src.OutboxInstanceId = bridge.MetisToEthereum, pair.L2.Instance.ID
			dst = ethereum
			source = OutboxView{Client: metis.Client, Outbox: pair.L2.Outbox}
		}
		msg, _, err := bridge.DecodeMessage(src, m.SourceNonce, m.Envelope)
		if err != nil || msg.ID != m.MessageID {
			t.Fatal("source envelope mismatch", m.MessageID, err)
		}
		appends, err := source.Messages(ctx, src, m.SourceReceipt)
		if err != nil {
			t.Fatal("missing source receipt", m.SourceReceipt, err)
		}
		found := false
		for _, a := range appends {
			if a.Message.ID != msg.ID {
				continue
			}
			raw, err := a.Message.Archive()
			if err != nil || !bytes.Equal(raw, m.Envelope) || a.Message.SourceNonce != m.SourceNonce || a.FeeVersion == 0 || a.FeeAmount == nil || found {
				t.Fatal("inconsistent source append", msg.ID, err)
			}
			found = true
		}
		if !found {
			t.Fatal("missing source append", msg.ID)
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
			// On restart the observed disabled tip can be orphaned when the
			// pause and release are re-included together. Never treat the old
			// observation as authoritative on the replacement branch.
			if m.Direction == "m2e" && observation.Stage == "message-disabled" && observation.Status == bridge.StatusDisabled {
				dst.Block = observation.TargetBlock
				if _, err := dst.Delivery(ctx, msg); err != nil {
					sources, err := jsonfile.Read[struct{ EL0 string }](filepath.Join(work, "sources.json"))
					if err != nil {
						t.Fatal(err)
					}
					peer := connect(network{RPC: sources.EL0, Dispatcher: dst.Dispatcher})
					var pause, release common.Hash
					for _, op := range run.Operations {
						if !src.TargetChainId.IsUint64() || op.ChainID != src.TargetChainId.Uint64() {
							continue
						}
						if op.Method == "pauseDelivery" && op.Enabled {
							pause = op.Hash
						}
						if op.Method == "setMessageDisabled" && !op.Enabled && op.MessageID == msg.ID {
							release = op.Hash
						}
					}
					checkOrphanedRestriction(t, dst, peer, msg, pause, release)
					observations++
					continue
				}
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
		if m.TargetReceipt == (common.Hash{}) {
			if m.Direction != "e2m" || msg.MessageType != bridge.GenericCallKind || m.Status != bridge.StatusNone || m.TargetBlock == (common.Hash{}) {
				t.Fatal("invalid unexecuted Generic", msg.ID)
			}
			check(m.TargetBlock, bridge.StatusNone)
			pending++
			continue
		}
		a, err := dst.ConfirmedAttempt(ctx, m.TargetReceipt, msg)
		if err != nil || a.Outcome == nil || a.Outcome.Code != bridge.StatusSucceeded || a.BlockEndResult == nil || *a.BlockEndResult != *a.Outcome || m.Status != bridge.StatusSucceeded {
			t.Fatal("missing execution event", msg.ID, err)
		}
		check(a.Block, m.Status)
	}
	if pending != 1 {
		t.Fatal("expected one pending Generic", pending)
	}

	if observations != 6 {
		t.Fatal("expected one deposit and five withdrawal observations", observations)
	}
	if controls != 4 {
		t.Fatal("expected disable and release in each direction", controls)
	}
}

// Retained fork state is used only to audit the recorded observation. Both
// normal views must reject it. Prove the independent finalized outcomes too.
func checkOrphanedRestriction(t *testing.T, dst, peer DispatcherView, msg bridge.Message, pause, release common.Hash) {
	ctx := t.Context()
	peer.Block = dst.Block
	header, err := peer.Client.HeaderByHash(ctx, dst.Block)
	if err != nil || header.Hash() != dst.Block {
		t.Fatal("missing retained Ethereum observation", dst.Block, err)
	}
	if _, err := peer.Delivery(ctx, msg); err == nil {
		t.Fatal("accepted orphaned observation", dst.Block)
	}
	slot := bridge.MessageStatusSlot(msg.ID)
	word, err := peer.Client.StorageAtHash(ctx, dst.Dispatcher, slot, dst.Block)
	disabled := common.BigToHash(big.NewInt(int64(bridge.StatusDisabled)))
	if err != nil || !bytes.Equal(word, disabled[:]) {
		t.Fatal("unexpected orphan restriction", dst.Block, err)
	}
	final, err := dst.Client.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	if err != nil || final.Number.Cmp(header.Number) < 0 {
		t.Fatal("replacement not finalized", err)
	}
	replacement, err := dst.Client.HeaderByNumber(ctx, header.Number)
	if err != nil || replacement.Hash() == dst.Block {
		t.Fatal("missing replacement", err)
	}
	paused, err := canonicalReceipt(ctx, dst.Client, pause)
	if err != nil || paused.Status != 1 || len(paused.Logs) != 1 {
		t.Fatal("missing canonical pause", err)
	}
	enabled, err := canonicalReceipt(ctx, dst.Client, release)
	if err != nil || enabled.Status != 1 || len(enabled.Logs) != 1 || enabled.BlockHash != paused.BlockHash || enabled.TransactionIndex <= paused.TransactionIndex || enabled.BlockNumber.Cmp(header.Number) > 0 {
		t.Fatal("missing ordered canonical release", err)
	}
	p, r := paused.Logs[0], enabled.Logs[0]
	one, zero := common.BigToHash(big.NewInt(1)), common.Hash{}
	if p.Address != dst.Dispatcher || len(p.Topics) != 1 || p.Topics[0] != crypto.Keccak256Hash([]byte("DeliveryPaused(bool)")) || !bytes.Equal(p.Data, one[:]) ||
		r.Address != dst.Dispatcher || len(r.Topics) != 2 || r.Topics[0] != crypto.Keccak256Hash([]byte("MessageDisabled(bytes32,bool)")) || r.Topics[1] != msg.ID || !bytes.Equal(r.Data, zero[:]) {
		t.Fatal("wrong control logs")
	}
	parent, err := dst.Client.HeaderByHash(ctx, paused.BlockHash)
	if err != nil {
		t.Fatal(err)
	}
	dst.Block = parent.ParentHash
	if state, err := dst.Delivery(ctx, msg); err != nil || state.Status != bridge.StatusDisabled {
		t.Fatal("restriction missing before pause", state, err)
	}
	for _, block := range []common.Hash{paused.BlockHash, replacement.Hash()} {
		dst.Block = block
		if state, err := dst.Delivery(ctx, msg); err != nil || state.Status != bridge.StatusNone || !state.Paused {
			t.Fatal("expected canonical paused delivery", block, state, err)
		}
	}
	t.Logf("rejected orphan %s status=4, disabled parent %s, pause/release block %d in order, canonical replacement %d %s paused status=0", peer.Block, parent.ParentHash, paused.BlockNumber, header.Number, replacement.Hash())
}
