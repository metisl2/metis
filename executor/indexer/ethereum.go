package indexer

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/executor/imt"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

// EthereumSnapshot is the last block scanned on a verified finalized ancestry.
// The latest completed Beacon interval can trail Number during crash recovery.
type EthereumSnapshot struct {
	Number               uint64
	BlockHash, StateRoot common.Hash
	Root                 bridge.RootIdentity
	Deployed             bool
}
type ethereumPosition struct {
	EthereumSnapshot
	Genesis  common.Hash
	Finality l1source.Anchor
	Frontier imt.Frontier
}

type ethereumBlock struct {
	Header                   *types.Header
	Hub                      checkpoint.AccountOpening
	Implementation           *checkpoint.AccountOpening
	Receipts                 types.Receipts
	Transactions             types.Transactions
	DispatcherProof          *checkpoint.AccountOpening
	DispatcherImplementation *checkpoint.AccountOpening
}

var ethCursor = []byte("e2m/cursor")

func (x *Index) EthereumAt(number uint64) (EthereumSnapshot, error) {
	var s EthereumSnapshot
	raw, err := x.get(binary.BigEndian.AppendUint64([]byte("e2m/height/"), number))
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(raw, &s)
	return s, err
}

// SyncEthereum verifies a Beacon finality update rooted at the approved Genesis,
// indexes every intervening header and checks the Outbox storage against its state root.
func (x *Index) SyncEthereum(ctx context.Context, image *genesis.Image, source l1source.Reference) (EthereumSnapshot, error) {
	x.ethereumMu.Lock()
	defer x.ethereumMu.Unlock()
	client, err := ethclient.DialContext(ctx, source.ExecutionURL)
	if err != nil {
		return EthereumSnapshot{}, err
	}
	defer client.Close()
	p, err := x.ethereumStart(ctx, client, image)
	if err != nil {
		return p.EthereumSnapshot, err
	}
	history, child, err := source.Collect(ctx, image.SourceAuthority(), p.Finality)
	if err != nil {
		return p.EthereumSnapshot, err
	}
	if history == nil {
		return p.EthereumSnapshot, l1source.ErrReferencePending
	}
	order, err := child.CompareFinalized(p.Finality)
	if err != nil {
		return p.EthereumSnapshot, err
	}
	if child.Number >= image.Anchor().Number && child.Number <= p.Number {
		old, err := x.EthereumAt(child.Number)
		if err != nil {
			return p.EthereumSnapshot, err
		}
		if old.BlockHash != child.Execution || old.StateRoot != child.State {
			return p.EthereumSnapshot, l1source.ErrFinalityConflict
		}
	}
	if order <= 0 {
		return p.EthereumSnapshot, nil
	}
	// Collect already authenticated the endpoint; Successor also checks the supplied Beacon ancestry.
	child, err = history.Successor(image.SourceAuthority(), p.Finality)
	if errors.Is(err, l1source.ErrNotSuccessor) {
		return p.EthereumSnapshot, nil
	}
	if err != nil {
		return p.EthereumSnapshot, err
	}
	evidence, err := json.Marshal(history)
	if err != nil {
		return p.EthereumSnapshot, err
	}
	if err = x.db.Set(append([]byte("e2m/finality/"), child.Execution[:]...), evidence, pebble.Sync); err != nil {
		return p.EthereumSnapshot, err
	}
	return x.indexFinalizedHistory(ctx, client, image, &p, history, child)
}

func (x *Index) ethereumStart(ctx context.Context, client *ethclient.Client, image *genesis.Image) (ethereumPosition, error) {
	p := ethereumPosition{Genesis: image.Commitments.GenesisBlockID, Finality: image.Anchor()}
	data, err := x.get(ethCursor)
	switch {
	case errors.Is(err, pebble.ErrNotFound):
		header, err := client.HeaderByHash(ctx, p.Finality.Execution)
		if err != nil {
			return p, err
		}
		if header == nil || header.Hash() != p.Finality.Execution {
			return p, errors.New("approved Ethereum Genesis anchor header mismatch")
		}
		if err = x.applyEthereum(ctx, client, image, &p, header, nil); err != nil {
			return p, err
		}
	case err != nil:
		return p, err
	default:
		if err = json.Unmarshal(data, &p); err != nil {
			return p, err
		}
		if p.Genesis != image.Commitments.GenesisBlockID {
			return p, errors.New("ethereum index Genesis mismatch")
		}
	}
	if err = checkRecoveredFrontier(p.Root, &p.Frontier); err != nil {
		return p, err
	}
	indexed, err := x.EthereumAt(p.Number)
	if err != nil || indexed != p.EthereumSnapshot {
		return p, errors.New("durable Ethereum cursor differs from indexed height")
	}
	return p, nil
}

func (x *Index) indexFinalizedHistory(ctx context.Context, client *ethclient.Client, image *genesis.Image, p *ethereumPosition, history *l1source.History, child l1source.Anchor) (EthereumSnapshot, error) {
	for i := len(history.Execution) - 1; i >= -1; i-- {
		header := history.Evidence.Header
		var final *l1source.Anchor
		if i >= 0 {
			header = history.Execution[i]
		} else {
			final = &child
		}
		n := header.Number.Uint64()
		if n <= p.Number {
			if n == p.Number && header.Hash() != p.BlockHash {
				return p.EthereumSnapshot, l1source.ErrFinalityConflict
			}
			continue
		}
		if header.ParentHash != p.BlockHash || p.Number+1 != n {
			return p.EthereumSnapshot, errors.New("noncontiguous finalized Ethereum block")
		}
		if err := x.applyEthereum(ctx, client, image, p, header, final); err != nil {
			return p.EthereumSnapshot, fmt.Errorf("finalized Ethereum block %d: %w", n, err)
		}
	}
	return p.EthereumSnapshot, nil
}

func (x *Index) applyEthereum(ctx context.Context, client *ethclient.Client, image *genesis.Image, p *ethereumPosition, h *types.Header, final *l1source.Anchor) error {
	n := h.Number.Uint64()
	route, domain, capacity, ok := image.HubProfile(n)
	if !ok {
		return errors.New("missing Ethereum Outbox profile")
	}
	route, hubChange, err := x.deploymentAt(image.Commitments.GenesisBlockID, route, n)
	if err != nil {
		return err
	}
	id, err := domain.Hash()
	if err != nil {
		return err
	}
	block := gethrpc.BlockNumberOrHashWithHash(h.Hash(), true)
	treeSlot, rootSlot := hubKeys(id)
	keys := []common.Hash{checkpoint.ImplementationSlot, treeSlot, rootSlot}
	var hub checkpoint.AccountOpening
	if err = client.Client().CallContext(ctx, &hub, "eth_getProof", route.Proxy.Account, keys, block); err != nil {
		return err
	}
	proxy, err := hub.Open(h.Root, route.Proxy.Account)
	if err != nil {
		return err
	}
	current := *p
	if proxy == nil && p.Deployed {
		return errors.New("deployed Ethereum Outbox disappeared")
	}
	batch := x.db.NewBatch()
	defer func() { _ = batch.Close() }()
	// Keep the actual authenticated inputs locally even if the provider prunes.
	materials := ethereumBlock{Header: h, Hub: hub}
	if err = materials.readReceipts(ctx, client, block); err != nil {
		return err
	}
	if err = x.indexEthereumEvents(ctx, client, image, &materials, batch, route, hubChange, block); err != nil {
		return err
	}
	if err = materials.indexHub(ctx, client, batch, &current, proxy, route, domain, id, capacity, block); err != nil {
		return err
	}
	current.Number, current.BlockHash, current.StateRoot = n, h.Hash(), h.Root
	if final != nil {
		current.Finality = *final
	}
	if err = commitEthereum(batch, current, &materials); err != nil {
		return err
	}
	*p = current
	return nil
}

func (materials *ethereumBlock) readReceipts(ctx context.Context, client *ethclient.Client, block gethrpc.BlockNumberOrHash) error {
	h := materials.Header
	if h.TxHash == types.EmptyTxsHash && h.ReceiptHash == types.EmptyReceiptsHash {
		return nil
	}
	sourceBlock, err := client.BlockByHash(ctx, h.Hash())
	if err != nil {
		return err
	}
	materials.Transactions = sourceBlock.Transactions()
	receipts, err := client.BlockReceipts(ctx, block)
	if err != nil {
		return err
	}
	materials.Receipts = receipts
	for _, receipt := range receipts {
		if receipt == nil {
			return errors.New("missing Ethereum receipt")
		}
	}
	if types.DeriveSha(types.Receipts(receipts), trie.NewStackTrie(nil)) != h.ReceiptHash {
		return errors.New("ethereum receipt trie root mismatch")
	}
	return nil
}

func (x *Index) indexEthereumEvents(ctx context.Context, client *ethclient.Client, image *genesis.Image, materials *ethereumBlock, batch *pebble.Batch, route genesis.BridgeProxy, hubChange *DeploymentUpgrade, block gethrpc.BlockNumberOrHash) error {
	h := materials.Header
	n := h.Number.Uint64()
	dispatcher, _ := image.RefundDispatchers()
	dispatcher, receiverChange, err := x.deploymentAt(image.Commitments.GenesisBlockID, dispatcher, n)
	if err != nil {
		return err
	}
	found, err := indexRefunds(batch, h, materials.Transactions, materials.Receipts, dispatcher.Proxy.Account)
	if err != nil {
		return err
	}
	if err = checkDeploymentChange(h, materials.Transactions, materials.Receipts, route, hubChange); err != nil {
		return err
	}
	if err = checkDeploymentChange(h, materials.Transactions, materials.Receipts, dispatcher, receiverChange); err != nil {
		return err
	}
	if found || receiverChange != nil {
		var proof checkpoint.AccountOpening
		if err = client.Client().CallContext(ctx, &proof, "eth_getProof", dispatcher.Proxy.Account, []common.Hash{checkpoint.ImplementationSlot}, block); err != nil {
			return err
		}
		account, err := proof.Open(h.Root, dispatcher.Proxy.Account)
		if err != nil {
			return err
		}
		materials.DispatcherImplementation, err = openImplementation(ctx, client, dispatcher, h.Root, block, account)
		if err != nil {
			return err
		}
		materials.DispatcherProof = &proof
	}
	return nil
}

func (materials *ethereumBlock) indexHub(ctx context.Context, client *ethclient.Client, batch *pebble.Batch, current *ethereumPosition, proxy *checkpoint.OpenedAccount, route genesis.BridgeProxy, domain bridge.SourceDomain, id common.Hash, capacity uint64, block gethrpc.BlockNumberOrHash) error {
	h := materials.Header
	n := h.Number.Uint64()
	treeSlot, rootSlot := hubKeys(id)
	if proxy == nil {
		return nil
	}
	var err error
	materials.Implementation, err = openImplementation(ctx, client, route, h.Root, block, proxy)
	if err != nil {
		return err
	}
	packed, ok := proxy.Words[treeSlot]
	if !ok || packed.Big().BitLen() > 128 || binary.BigEndian.Uint64(packed[24:]) != capacity {
		return errors.New("historical Ethereum Outbox capacity mismatch")
	}
	count := binary.BigEndian.Uint64(packed[16:24])
	expected, ok := proxy.Words[rootSlot]
	if !ok {
		return errors.New("missing historical Ethereum Outbox root")
	}
	if err = appendReceipts(batch, &current.Root, &current.Frontier, materials.Receipts, domain, id, capacity, route.Proxy.Account, n); err != nil {
		return err
	}
	if current.Root.Root != expected || current.Root.RootGlobalCount != count {
		return errors.New("ethereum Outbox root/count mismatch")
	}
	current.Deployed = true
	return nil
}

func commitEthereum(batch *pebble.Batch, current ethereumPosition, materials *ethereumBlock) error {
	b, err := json.Marshal(materials)
	if err != nil {
		return err
	}
	if err = batch.Set(append([]byte("e2m/block/"), current.BlockHash[:]...), b, nil); err != nil {
		return err
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if err = batch.Set(ethCursor, raw, nil); err != nil {
		return err
	}
	s, err := json.Marshal(current.EthereumSnapshot)
	if err != nil {
		return err
	}
	if err = batch.Set(binary.BigEndian.AppendUint64([]byte("e2m/height/"), current.Number), s, nil); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}
