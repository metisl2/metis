package dapublisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	preparedapi "github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/l1source/checkpoint"
)

func readPreparedManifest(ctx context.Context, base string, id common.Hash, index uint32, network common.Hash) (da.Prepared, error) {
	b, err := preparedapi.ReadObject(ctx, base, da.MaxBatchBytes)
	if err != nil {
		return da.Prepared{}, err
	}
	var p da.Prepared
	if err = json.Unmarshal(b, &p); err != nil {
		return da.Prepared{}, err
	}
	got, err := p.Manifest.ID()
	if err != nil || got != id || p.Manifest.VerifyBlobHashes(p.BlobVersionedHashes) != nil ||
		(network != (common.Hash{}) && p.Manifest.NetworkInstanceID != network) || uint64(index) >= uint64(len(p.BlobVersionedHashes)) {
		return da.Prepared{}, errors.New("wrong prepared manifest or index")
	}
	return p, nil
}

func readPublication(ctx context.Context, base string, p da.Prepared, index uint32) (*types.BlobTxSidecar, []byte, error) {
	var blob kzg4844.Blob
	b, err := preparedapi.ReadObject(ctx, fmt.Sprintf("%s/blobs/%d", base, index), len(blob))
	if err != nil {
		return nil, nil, err
	}
	if len(b) != len(blob) {
		return nil, nil, errors.New("invalid blob extent")
	}
	copy(blob[:], b)
	c, err := kzg4844.BlobToCommitment(&blob)
	if err != nil {
		return nil, nil, err
	}
	sidecar := types.NewBlobTxSidecar(types.BlobSidecarVersion0, []kzg4844.Blob{blob}, []kzg4844.Commitment{c}, nil)
	hashes := sidecar.BlobHashes()
	if hashes[0] != p.BlobVersionedHashes[index] {
		return nil, nil, errors.New("prepared blob differs from indexed hash")
	}
	if err = sidecar.ToV1(); err != nil {
		return nil, nil, err
	}
	contract, err := registryABI()
	if err != nil {
		return nil, nil, err
	}
	// A signed slice can be retried unchanged if a reorg removes the initial registration.
	rangeProof, err := da.BlobRangeProof(p.BlobVersionedHashes, int(index), 1)
	if err != nil {
		return nil, nil, err
	}
	data, err := contract.Pack(publishDAMethod, p.Manifest, index, rangeProof)
	if err != nil {
		return nil, nil, err
	}
	return sidecar, data, nil
}

// verifySigningEndpoint pins contract reads to the signing endpoint's header.
func (view settlementView) verifySigningEndpoint(ctx context.Context, client *ethclient.Client) (*big.Int, error) {
	chain, err := client.ChainID(ctx)
	if err != nil {
		return nil, err
	}
	origin, err := client.HeaderByNumber(ctx, big.NewInt(0))
	if err != nil {
		return nil, err
	}
	if chain.String() != view.ChainID || origin.Hash() != view.GenesisHash {
		return nil, errors.New("publication endpoint differs from the approved Ethereum chain")
	}
	to := view.Address
	head, err := client.HeaderByNumber(ctx, view.Head.Number)
	if err != nil {
		return nil, err
	}
	if head.Hash() != view.Head.Hash() {
		return nil, errors.New("publication endpoint disagrees with approved L1 head")
	}
	if err := view.verifySigningImplementation(ctx, client, head.Hash()); err != nil {
		return nil, err
	}
	contract, err := registryABI()
	if err != nil {
		return nil, err
	}
	for _, field := range []struct {
		method   string
		expected common.Hash
	}{{"settlementInstance", view.Instance}, {"settlementProfile", view.Profile}, {"network", view.Network}} {
		query, err := contract.Pack(field.method)
		if err != nil {
			return nil, err
		}
		raw, err := client.CallContractAtHash(ctx, ethereum.CallMsg{To: &to, Data: query}, head.Hash())
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(raw, field.expected[:]) || field.expected == (common.Hash{}) {
			return nil, errors.New("publication endpoint differs from approved settlement target")
		}
	}
	return chain, nil
}

// Check an execution override against the same approved proxy and implementation.
func (view settlementView) verifySigningImplementation(ctx context.Context, client *ethclient.Client, block common.Hash) error {
	if view.ProxyCodeHash == (common.Hash{}) {
		return nil
	}
	proxy, err := client.CodeAtHash(ctx, view.Address, block)
	if err != nil {
		return err
	}
	slot, err := client.StorageAtHash(ctx, view.Address, checkpoint.ImplementationSlot, block)
	if err != nil {
		return err
	}
	implementation, err := client.CodeAtHash(ctx, view.Implementation, block)
	if err != nil {
		return err
	}
	if crypto.Keccak256Hash(proxy) != view.ProxyCodeHash ||
		common.BytesToHash(slot) != common.BytesToHash(view.Implementation[:]) ||
		crypto.Keccak256Hash(implementation) != view.ImplementationCodeHash {
		return errors.New("publication endpoint differs from the approved settlement implementation")
	}
	return nil
}

var registryABI = sync.OnceValues(func() (abi.ABI, error) {
	artifact, err := jsonfile.Read[struct{ ABI json.RawMessage }]("contracts/out/L1Settlement.sol/L1Settlement.json")
	if err != nil {
		return abi.ABI{}, err
	}
	return abi.JSON(bytes.NewReader(artifact.ABI))
})

type frozenPosition struct {
	registry common.Address
	batch    common.Hash
	index    uint32
	hashes   []common.Hash
}

// publicationIndex maps the frozen Batch position to the claimed transaction index.
func (p frozenPosition) publicationIndex(event abi.Event, log *types.Log) (relative, count uint32, covered bool, err error) {
	if log.Address != p.registry || len(log.Topics) != 2 || log.Topics[0] != event.ID || log.Topics[1] != p.batch || len(log.Data) != 2*common.HashLength {
		return 0, 0, false, nil
	}
	args, err := event.Inputs.NonIndexed().Unpack(log.Data)
	if err != nil {
		return 0, 0, false, err
	}
	offset, count := args[0].(uint32), args[1].(uint32)
	if offset > p.index {
		return 0, 0, false, nil
	}
	relative = p.index - offset
	return relative, count, relative < count, nil
}

func (p frozenPosition) registeredReceipt(event abi.Event, receipt *types.Receipt, hashes []common.Hash) (bool, error) {
	for _, log := range receipt.Logs {
		index, count, covered, err := p.publicationIndex(event, log)
		if err != nil {
			return false, err
		}
		if covered && uint64(count) == uint64(len(hashes)) && hashes[index] == p.hashes[0] {
			return true, nil
		}
	}
	return false, nil
}

func canonicalReceipt(ctx context.Context, client *ethclient.Client, hash common.Hash) (*types.Receipt, error) {
	receipt, err := client.TransactionReceipt(ctx, hash)
	if errors.Is(err, ethereum.NotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if receipt.TxHash != hash || receipt.BlockNumber == nil {
		return nil, errors.New("invalid carrier receipt")
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		return nil, nil
	}
	header, err := client.HeaderByNumber(ctx, receipt.BlockNumber)
	if err != nil {
		return nil, err
	}
	if header.Hash() != receipt.BlockHash {
		return nil, nil
	}
	return receipt, nil
}

func (p frozenPosition) findRegistration(ctx context.Context, client *ethclient.Client, head *types.Header) (*types.Receipt, *types.Transaction, error) {
	// A different authorized publisher (or an older local journal) can
	// already have registered this exact frozen position.
	contract, err := registryABI()
	if err != nil {
		return nil, nil, err
	}
	event := contract.Events["DAPublished"]
	number, registered, err := p.publicationAtHead(ctx, client, contract, head)
	if err != nil || !registered {
		return nil, nil, err
	}
	logs, err := client.FilterLogs(ctx, ethereum.FilterQuery{Addresses: []common.Address{p.registry}, ToBlock: number, Topics: [][]common.Hash{{event.ID}, {p.batch}}})
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range logs {
		if entry.Removed {
			continue
		}
		// BatchID searches return all slices. Avoid looking up unrelated carriers.
		_, _, covered, err := p.publicationIndex(event, &entry)
		if err != nil {
			return nil, nil, err
		}
		if !covered {
			continue
		}
		receipt, err := canonicalReceipt(ctx, client, entry.TxHash)
		if err != nil {
			return nil, nil, err
		}
		if receipt == nil || receipt.BlockNumber.Cmp(number) > 0 || receipt.BlockHash != entry.BlockHash {
			continue
		}
		carrier, pending, err := client.TransactionByHash(ctx, entry.TxHash)
		if errors.Is(err, ethereum.NotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if pending || carrier.Hash() != entry.TxHash || carrier.Type() != types.BlobTxType {
			continue
		}
		ok, err := p.registeredReceipt(event, receipt, carrier.BlobHashes())
		if err != nil {
			return nil, nil, err
		}
		if ok {
			return receipt, carrier, nil
		}
	}
	return nil, nil, errors.New("registered publication has no canonical carrier receipt")
}

func (p frozenPosition) publicationAtHead(ctx context.Context, client *ethclient.Client, contract abi.ABI, head *types.Header) (*big.Int, bool, error) {
	if head == nil {
		var err error
		head, err = client.HeaderByNumber(ctx, nil)
		if err != nil {
			return nil, false, err
		}
	}
	query, err := contract.Pack("publishedBitmap", p.batch)
	if err != nil {
		return nil, false, err
	}
	raw, err := client.CallContractAtHash(ctx, ethereum.CallMsg{To: &p.registry, Data: query}, head.Hash())
	if err != nil {
		return nil, false, err
	}
	values, err := contract.Unpack("publishedBitmap", raw)
	if err != nil {
		return nil, false, err
	}
	return head.Number, values[0].(*big.Int).Bit(int(p.index)) == 1, nil
}

func archivePublication(ctx context.Context, archives dastore.Archives, tx *types.Transaction, prepared string, id common.Hash, index uint32, hashes []common.Hash) error {
	m, sidecar, err := frozenPublication(tx, id, index, hashes)
	if err != nil {
		return err
	}
	blobs := make([]kzg4844.Blob, len(hashes))
	base := strings.TrimRight(prepared, "/") + "/batches/" + id.Hex()
	for i, hash := range hashes {
		var sourceErr error
		switch {
		case i == int(index):
			blobs[i], sourceErr = dastore.DecodeBlob(sidecar.Blobs[0][:], hash)
			if sourceErr != nil {
				return fmt.Errorf("signed Batch %s Blob %d: %w", id, i, sourceErr)
			}
		case prepared != "":
			var data []byte
			data, sourceErr = preparedapi.ReadObject(ctx, fmt.Sprintf("%s/blobs/%d", base, i), len(blobs[i]))
			if sourceErr == nil {
				blobs[i], sourceErr = dastore.DecodeBlob(data, hash)
			}
		default:
			sourceErr = preparedapi.ErrNotAvailable
		}
		if sourceErr != nil {
			blobs[i], err = archives.ReadBlob(ctx, m, id, i, hash)
			if err != nil {
				return errors.Join(sourceErr, err)
			}
		}
	}
	return archives.Archive(ctx, m, id, blobs)
}

const publishDAMethod = "publishDA"

func frozenPublication(tx *types.Transaction, id common.Hash, index uint32, hashes []common.Hash) (da.BatchManifest, *types.BlobTxSidecar, error) {
	var m da.BatchManifest
	contract, err := registryABI()
	if err != nil {
		return m, nil, err
	}
	data := tx.Data()
	method, err := contract.MethodById(data)
	if err != nil || method.Name != publishDAMethod {
		return m, nil, errors.New("signed transaction is not a DA publication")
	}
	args, err := method.Inputs.Unpack(data[len(method.ID):])
	if err != nil {
		return m, nil, err
	}
	m = *abi.ConvertType(args[0], new(da.BatchManifest)).(*da.BatchManifest)
	got, err := m.ID()
	sidecar := tx.BlobTxSidecar()
	if err != nil || got != id || args[1].(uint32) != index ||
		m.VerifyBlobHashes(hashes) != nil || uint64(index) >= uint64(len(hashes)) || sidecar == nil || len(sidecar.Blobs) != 1 ||
		len(tx.BlobHashes()) != 1 || tx.BlobHashes()[0] != hashes[index] {
		return m, nil, errors.New("signed publication differs from frozen Batch")
	}
	proof, err := da.BlobRangeProof(hashes, int(index), 1)
	if err != nil || !slices.EqualFunc(proof, args[2].([][32]byte), func(a common.Hash, b [32]byte) bool { return a == b }) {
		return m, nil, errors.New("signed range proof differs from frozen Batch")
	}
	return m, sidecar, nil
}
