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
	"time"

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
	"github.com/metisl2/metis/internal/l1sync"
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

func (a *account) findRegistration(ctx context.Context, o *publicationObservation, head *types.Header) (*types.Receipt, error) {
	p := frozenPosition{o.Target.Address, o.BatchID, o.Index, o.BlobHashes}
	contract, err := registryABI()
	if err != nil {
		return nil, err
	}
	registered, err := p.publicationAtHead(ctx, a.client, contract, head)
	if err != nil || !registered {
		return nil, err
	}
	s, err := a.resumeSearch(ctx, o, head)
	if err != nil {
		return nil, err
	}
	event := contract.Events["DAPublished"]
	startVersion := s.NextVersion
	receipt, lookupErr := a.knownRegistration(ctx, o, p, event, head.Number, s)
	if receipt != nil || ctx.Err() != nil {
		return receipt, errors.Join(lookupErr, ctx.Err())
	}
	checkedReceipts := startVersion != s.NextVersion
	if retry := s.Retry; retry != nil {
		// Do not spend the candidate's fresh window fetching the same
		// log page again. NextLog already points past this candidate.
		receipt, err = p.carrierReceipt(ctx, a.client, event, retry.TxHash, retry.BlockHash, s.Next)
		if receipt != nil {
			return receipt, nil
		}
		s.Retry = nil
		checkedReceipts = true
		lookupErr = errors.Join(lookupErr, err)
		if ctx.Err() != nil {
			return nil, errors.Join(lookupErr, ctx.Err())
		}
	}
	receipt, err = a.searchRegistration(ctx, o, p, event, s, checkedReceipts)
	if err != nil {
		return nil, errors.Join(lookupErr, err)
	}
	return receipt, nil
}

// Give each known hash a turn before historical logs. If a lookup exhausts
// a fresh round, resume after it. A later hash that got only the tail of a
// round can retry first on the next one.
func (a *account) knownRegistration(ctx context.Context, o *publicationObservation, p frozenPosition, event abi.Event, number *big.Int, s *carrierSearch) (*types.Receipt, error) {
	count := len(o.SignedVersions)
	if known := o.Included; known != nil && !slices.Contains(o.SignedVersions, known.TxHash) {
		count++
	}
	var lookupErr error
	start := s.NextVersion
	for i := start; i < count; i++ {
		var receipt *types.Receipt
		var err error
		if i < len(o.SignedVersions) {
			// The local signature already commits to the frozen Blob.
			receipt, err = canonicalReceipt(ctx, a.client, o.SignedVersions[i])
			if receipt != nil && err == nil && receipt.BlockNumber.Cmp(number) <= 0 {
				ok, e := p.registeredReceipt(event, receipt, o.BlobHashes)
				if e != nil || ok {
					return receipt, e
				}
			}
		} else {
			known := o.Included
			receipt, err = p.carrierReceipt(ctx, a.client, event, known.TxHash, known.BlockHash, number.Uint64())
			if receipt != nil {
				return receipt, nil
			}
		}
		lookupErr = errors.Join(lookupErr, err)
		if ctx.Err() != nil && i != start {
			break
		}
		s.NextVersion = i + 1
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lookupErr
}

// Reuse completed pages across head advances only while the original
// sampled head is still canonical. RPC failures leave the cursor intact.
func (a *account) resumeSearch(ctx context.Context, o *publicationObservation, head *types.Header) (*carrierSearch, error) {
	height := head.Number.Uint64()
	if s := o.Search; s != nil && s.AnchorHeight <= height {
		err := a.checkCanonical(ctx, s.AnchorHeight, s.AnchorHash)
		if err == nil {
			return s, nil
		}
		if !errors.Is(err, errViewChanged) {
			return nil, err
		}
	}
	o.Search = &carrierSearch{AnchorHeight: height, AnchorHash: head.Hash(), Next: height, Window: l1sync.LogWindow}
	return o.Search, nil
}

// Search newest first. Geth can enforce a smaller rpc.rangelimit than
// the normal log window. Retry the same upper bound with a shorter page.
func (a *account) searchRegistration(ctx context.Context, o *publicationObservation, p frozenPosition, event abi.Event, s *carrierSearch, checkedReceipts bool) (*types.Receipt, error) {
	start := a.view.FromBlock
	query := ethereum.FilterQuery{Addresses: []common.Address{p.registry}, Topics: [][]common.Hash{{event.ID}, {p.batch}}}
	var lookupErr error
	for s.Next >= start {
		last := s.Next
		first := last - min(s.Window-1, last-start)
		query.FromBlock, query.ToBlock = new(big.Int).SetUint64(first), new(big.Int).SetUint64(last)
		logs, err := a.client.FilterLogs(ctx, query)
		if err != nil {
			if first < last && strings.Contains(strings.ToLower(err.Error()), "block range") {
				s.Window = (last - first + 1) / 2
				s.NextLog = 0
				continue
			}
			// Give a page cut short by receipt checks a full round. If
			// that also fails, revisit local evidence during the outage.
			if !checkedReceipts || !errors.Is(err, context.DeadlineExceeded) {
				s.NextVersion = 0
			}
			return nil, errors.Join(lookupErr, err)
		}
		receipt, err := p.searchPage(ctx, a.client, event, s, logs)
		if receipt != nil {
			return receipt, nil
		}
		if err != nil {
			lookupErr = errors.Join(lookupErr, err)
		}
		if ctx.Err() != nil || s.Retry != nil {
			return nil, errors.Join(lookupErr, ctx.Err())
		}
		if first == start {
			break
		}
		s.Next, s.NextLog = first-1, 0
	}
	// A complete pass without proof must revisit missing receipts and
	// any duplicate publications mined since the search began.
	o.Search = nil
	return nil, errors.Join(lookupErr, errors.New("registered publication has no canonical carrier receipt"))
}

// Leave time for overlapping carriers. Save the first timeout for a
// full-window retry while continuing to look for a faster proof.
func (p frozenPosition) searchPage(ctx context.Context, client *ethclient.Client, event abi.Event, s *carrierSearch, logs []types.Log) (*types.Receipt, error) {
	var lookupErr error
	for i, entry := range logs {
		if ctx.Err() != nil {
			break
		}
		if i < s.NextLog || entry.Removed {
			continue
		}
		_, _, covered, err := p.publicationIndex(event, &entry)
		if err != nil || !covered {
			lookupErr = errors.Join(lookupErr, err)
			continue
		}
		lookup := ctx
		var cancel context.CancelFunc
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(logs) {
			lookup, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		}
		receipt, err := p.carrierReceipt(lookup, client, event, entry.TxHash, entry.BlockHash, s.Next)
		if cancel != nil {
			cancel()
		}
		if receipt != nil {
			return receipt, nil
		}
		lookupErr = errors.Join(lookupErr, err)
		if s.Retry == nil {
			s.NextLog = i + 1
			if errors.Is(err, context.DeadlineExceeded) {
				s.Retry = &carrierCandidate{TxHash: entry.TxHash, BlockHash: entry.BlockHash}
			}
		}
	}
	return nil, lookupErr
}

func (p frozenPosition) carrierReceipt(ctx context.Context, client *ethclient.Client, event abi.Event, hash, block common.Hash, through uint64) (*types.Receipt, error) {
	receipt, err := canonicalReceipt(ctx, client, hash)
	if err != nil || receipt == nil || receipt.BlockNumber.Uint64() > through || receipt.BlockHash != block {
		return nil, err
	}
	carrier, pending, err := client.TransactionByHash(ctx, hash)
	if errors.Is(err, ethereum.NotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if pending || carrier.Hash() != hash || carrier.Type() != types.BlobTxType {
		return nil, nil
	}
	ok, err := p.registeredReceipt(event, receipt, carrier.BlobHashes())
	if err != nil || !ok {
		return nil, err
	}
	return receipt, nil
}

func (p frozenPosition) publicationAtHead(ctx context.Context, client *ethclient.Client, contract abi.ABI, head *types.Header) (bool, error) {
	query, err := contract.Pack("publishedBitmap", p.batch)
	if err != nil {
		return false, err
	}
	raw, err := client.CallContractAtHash(ctx, ethereum.CallMsg{To: &p.registry, Data: query}, head.Hash())
	if err != nil {
		return false, err
	}
	values, err := contract.Unpack("publishedBitmap", raw)
	if err != nil {
		return false, err
	}
	return values[0].(*big.Int).Bit(int(p.index)) == 1, nil
}

func (a *account) archivePublication(ctx context.Context, archives dastore.Archives, tx *types.Transaction) error {
	o := a.task
	m, sidecar, err := frozenPublication(tx, o.BatchID, o.Index, o.BatchHashes)
	if err != nil {
		return err
	}
	signed := sidecar.Blobs[0][:]
	if _, err = dastore.DecodeBlob(signed, o.BatchHashes[o.Index]); err != nil {
		return fmt.Errorf("signed Batch %s Blob %d: %w", o.BatchID, o.Index, err)
	}
	base := strings.TrimRight(a.Prepared, "/") + "/batches/" + o.BatchID.Hex()
	return archives.Archive(ctx, m, o.BatchID, o.BatchHashes, func(ctx context.Context, i int) ([]byte, error) {
		if i == int(o.Index) {
			return signed, nil
		}
		if a.Prepared == "" {
			return nil, preparedapi.ErrNotAvailable
		}
		read, cancel := context.WithTimeout(ctx, a.manager.Policy.RPCTimeout)
		defer cancel()
		return preparedapi.ReadObject(read, fmt.Sprintf("%s/blobs/%d", base, i), len(signed))
	})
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
