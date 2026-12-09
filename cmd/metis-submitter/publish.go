package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/storage"
)

var errNotAvailable = errors.New("requested object is unavailable")

var errObjectTooLarge = errors.New("read exceeds object limit")

func temporarilyUnavailable(err error) bool {
	var n *net.OpError
	if status, ok := errors.AsType[rpc.HTTPError](err); ok {
		switch status.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, l1source.ErrReferencePending) || errors.Is(err, errNotAvailable) || errors.As(err, &n) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)
}

func get(ctx context.Context, url string, maxBytes int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil) // #nosec G704 -- operator-selected Prepared or source endpoint.
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req) // #nosec G704 -- operator-selected Prepared or source endpoint.
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
		return nil, errNotAvailable
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if len(b) > maxBytes {
		return nil, errObjectTooLarge
	}
	return b, err
}

func publishCommand(source *string) *cobra.Command {
	cmd := &cobra.Command{Use: "publish BATCH_ID", Args: cobra.ExactArgs(1), Short: "Publish one frozen Blob position using an authorized Fulu account"}
	f := cmd.Flags()
	url := f.String("prepared", "", "Prepared API URL")
	endpoint := f.String("el", "", "Ethereum execution RPC")
	route := f.String("route", "", "approved Ethereum settlement route")
	_ = cmd.MarkFlagRequired("route")
	keyfile := f.String("key", "", "publisher private key file")
	journal := f.String("journal", "", "publisher transaction journal")
	archiveConfig := f.String("archive-config", "", "JSON array of required S3 DA archives")
	_ = cmd.MarkFlagRequired("archive-config")
	index := f.Uint32("index", 0, "Manifest blob offset")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		archives, err := dastore.Open(cmd.Context(), *archiveConfig)
		if err != nil {
			return err
		}
		// The publisher reads the approved network commitments without rebuilding the migrated execution state.
		img, err := genesis.BuildInstalled(*source, "contracts/out")
		if err != nil {
			return err
		}
		view, err := readSettlementView(cmd.Context(), *route, img)
		if err != nil {
			return err
		}
		el := *endpoint
		if el == "" {
			el = view.Execution
		}
		return publish(cmd.Context(), args[0], *url, el, *keyfile, *journal, *index, archives, view)
	}

	return cmd
}

func readPreparedManifest(ctx context.Context, base string, id common.Hash, index uint32, network common.Hash) (da.Prepared, error) {
	b, err := get(ctx, base, da.MaxBatchBytes)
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
	b, err := get(ctx, fmt.Sprintf("%s/blobs/%d", base, index), len(blob))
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

type publicationState uint8

const (
	newPublication publicationState = iota
	retrySigned
	nonceConsumed
	included
)

func pending(ctx context.Context, store ethdb.KeyValueReader, task []byte, client *ethclient.Client, sender, to common.Address, id common.Hash, index uint32, observation *publicationObservation) (*types.Transaction, publicationState, error) {
	found, err := store.Has(task)
	if err != nil {
		return nil, newPublication, err
	}
	if !found {
		if len(observation.BlobHashes) == 0 {
			return nil, newPublication, nil
		}
		receipt, winner, err := (frozenPosition{to, id, index, observation.BlobHashes}).findRegistration(ctx, client, nil)
		if err != nil {
			return nil, newPublication, err
		}
		observation.reconcile(receipt)
		if receipt != nil {
			return winner, included, nil
		}
		return nil, newPublication, nil
	}
	tx, err := signedPublication(store, task)
	if err != nil {
		return nil, newPublication, err
	}
	return reconcilePublication(ctx, store, client, sender, id, index, observation, tx)
}

func reconcilePublication(ctx context.Context, store ethdb.KeyValueReader, client *ethclient.Client, sender common.Address, id common.Hash, index uint32, observation *publicationObservation, tx *types.Transaction) (*types.Transaction, publicationState, error) {
	winner, receipt, err := signedRegistration(ctx, store, client, tx, id, index, observation.SignedVersions)
	if err != nil {
		return nil, newPublication, err
	}
	if receipt != nil {
		observation.reconcile(receipt)
		return winner, included, nil
	}
	// Use the same chain state to decide whether both the nonce is consumed
	// and its intended position is missing, including across a head rollback.
	head, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, newPublication, err
	}
	receipt, actual, err := (frozenPosition{*tx.To(), id, index, tx.BlobHashes()}).findRegistration(ctx, client, head)
	if err != nil {
		return nil, newPublication, err
	}
	observation.reconcile(receipt)
	if receipt != nil {
		return actual, included, nil
	}
	nonce, err := client.NonceAtHash(ctx, sender, head.Hash())
	if err != nil {
		return nil, newPublication, err
	}
	if nonce > tx.Nonce() {
		return tx, nonceConsumed, nil
	}
	return tx, retrySigned, nil
}

func signPublication(ctx context.Context, client *ethclient.Client, key *ecdsa.PrivateKey, to common.Address, data []byte, sidecar *types.BlobTxSidecar, chain *big.Int, prior *types.Transaction) (*types.Transaction, error) {
	sender := crypto.PubkeyToAddress(key.PublicKey)
	hashes := sidecar.BlobHashes()
	nonce, err := client.PendingNonceAt(ctx, sender)
	if err != nil {
		return nil, err
	}
	tip, err := client.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, err
	}
	head, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, err
	}
	cap := new(big.Int).Add(new(big.Int).Lsh(head.BaseFee, 1), tip)
	fee, err := client.BlobBaseFee(ctx)
	if err != nil {
		return nil, err
	}
	reuse := prior != nil && head.BaseFee.Cmp(prior.GasFeeCap()) <= 0 && fee.Cmp(prior.BlobGasFeeCap()) <= 0
	fee.Lsh(fee, 1)
	if reuse {
		tip, cap, fee = prior.GasTipCap(), prior.GasFeeCap(), prior.BlobGasFeeCap()
	} else if prior != nil {
		nonce = prior.Nonce()
		tip = replacementCap(tip, prior.GasTipCap())
		cap = replacementCap(cap, prior.GasFeeCap())
		fee = replacementCap(fee, prior.BlobGasFeeCap())
	}
	gas, err := client.EstimateGas(ctx, ethereum.CallMsg{From: sender, To: &to, Data: data, GasTipCap: tip, GasFeeCap: cap, BlobGasFeeCap: fee, BlobHashes: hashes})
	if err != nil {
		return nil, err
	}
	if reuse {
		return prior, nil
	}
	return types.SignNewTx(key, types.LatestSignerForChainID(chain), &types.BlobTx{ChainID: uint256.MustFromBig(chain), Nonce: nonce, GasTipCap: uint256.MustFromBig(tip), GasFeeCap: uint256.MustFromBig(cap), Gas: gas + params.TxGas, To: to, Value: new(uint256.Int), Data: data, BlobFeeCap: uint256.MustFromBig(fee), BlobHashes: hashes, Sidecar: sidecar})
}

func publish(parent context.Context, batchID, url, endpoint, keyfile, journal string, index uint32, archives dastore.Archives, view settlementView) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	var id common.Hash
	if err := id.UnmarshalText([]byte(batchID)); err != nil {
		return err
	}
	if view.Address == (common.Address{}) || journal == "" {
		return errors.New("contract and journal required")
	}
	to := view.Address
	client, err := ethclient.DialContext(ctx, endpoint)
	if err != nil {
		return err
	}
	defer client.Close()
	chain, err := view.verifySigningEndpoint(ctx, client)
	if err != nil {
		return err
	}
	key, err := crypto.LoadECDSA(keyfile)
	if err != nil {
		return err
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	store, err := storage.OpenSignerJournal(filepath.Join(journal, view.GenesisHash.Hex(), to.Hex(), sender.Hex()))
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	task := fmt.Appendf(nil, "%s/%s/%d", view.Key(), id, index)
	observation := publicationObservation{BatchID: id, Index: index, Publisher: sender, Network: view.Network, Target: view.SettlementTarget}
	if err := observation.load(store); err != nil {
		return err
	}
	tx, state, err := pending(ctx, store, task, client, sender, to, id, index, &observation)
	if err != nil {
		return err
	}
	if state == included {
		return observation.reportIncluded(store)
	}
	if !observation.LastCheckedAt.IsZero() {
		if err = observation.save(store); err != nil {
			return err
		}
	}
	next, err := prepareTransaction(ctx, client, key, chain, to, url, id, index, tx, state, &observation)
	if err != nil {
		return err
	}
	if observation.Included != nil {
		return observation.reportIncluded(store)
	}
	if tx == nil || tx.Hash() != next.Hash() {
		if err = saveTransaction(store, task, next, &observation); err != nil {
			return err
		}
	}
	return archiveAndSubmit(ctx, client, next, url, id, index, store, &observation, archives)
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
	head, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, err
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

func archiveAndSubmit(ctx context.Context, client *ethclient.Client, tx *types.Transaction, prepared string, id common.Hash, index uint32, store ethdb.KeyValueStore, observation *publicationObservation, archives dastore.Archives) error {
	if err := archivePublication(ctx, archives, tx, prepared, id, index, observation.BatchHashes); err != nil {
		return err
	}
	return submit(ctx, client, tx, id, index, store, observation)
}

func submit(ctx context.Context, client *ethclient.Client, tx *types.Transaction, id common.Hash, index uint32, store ethdb.KeyValueStore, observation *publicationObservation) error {
	if observation.FirstBroadcastAttempt == nil {
		observation.FirstBroadcastAttempt = &broadcastObservation{tx.Hash(), time.Now().UTC()}
		if err := observation.save(store); err != nil {
			return err
		}
	}
	if err := client.SendTransaction(ctx, tx); err != nil {
		if _, _, lookup := client.TransactionByHash(ctx, tx.Hash()); lookup != nil {
			return err
		}
	}
	if observation.FirstBroadcastObserved == nil {
		observation.FirstBroadcastObserved = &broadcastObservation{tx.Hash(), time.Now().UTC()}
		if err := observation.save(store); err != nil {
			return err
		}
	}
	// A different signed version at the same nonce may win after this broadcast.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		_, state, err := reconcilePublication(ctx, store, client, observation.Publisher, id, index, observation, tx)
		if err != nil {
			return err
		}
		switch state {
		case included:
			return observation.reportIncluded(store)
		case nonceConsumed:
			return errors.New("nonce consumed without registering the requested publication")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func saveTransaction(store ethdb.KeyValueStore, task []byte, tx *types.Transaction, observation *publicationObservation) error {
	raw, err := tx.MarshalBinary()
	if err != nil {
		return err
	}
	batch := store.NewBatch()
	defer batch.Close()
	// The task holds the newest sidecar. Move it to its hash key only when
	// a replacement supersedes it, keeping one durable copy per signed version.
	exists, err := store.Has(task)
	if err != nil {
		return err
	}
	if exists {
		previous, err := store.Get(task)
		if err != nil {
			return err
		}
		var old types.Transaction
		if err = old.UnmarshalBinary(previous); err != nil {
			return err
		}
		if old.Hash() != tx.Hash() {
			if err = batch.Put(old.Hash().Bytes(), previous); err != nil {
				return err
			}
		}
		if len(observation.SignedVersions) == 0 {
			observation.SignedVersions = append(observation.SignedVersions, old.Hash())
		}
	}
	if !slices.Contains(observation.SignedVersions, tx.Hash()) {
		observation.SignedVersions = append(observation.SignedVersions, tx.Hash())
	}
	if err = observation.put(batch); err != nil {
		return err
	}
	if err = batch.Put(task, raw); err != nil {
		return err
	}
	if err = batch.Write(); err != nil {
		return err
	}
	return store.SyncKeyValue()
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

func replacementCap(market, previous *big.Int) *big.Int {
	factor := new(big.Int).SetUint64(100 + blobpool.DefaultConfig.PriceBump)
	minimum := new(big.Int).Mul(previous, factor)
	minimum.Div(minimum, big.NewInt(100))
	if minimum.Cmp(market) > 0 {
		return minimum
	}
	return market
}

func prepareTransaction(ctx context.Context, client *ethclient.Client, key *ecdsa.PrivateKey, chain *big.Int, to common.Address, url string, id common.Hash, index uint32, prior *types.Transaction, state publicationState, observation *publicationObservation) (*types.Transaction, error) {
	if prior != nil {
		data, sidecar := prior.Data(), prior.BlobTxSidecar()
		if state == nonceConsumed {
			prior = nil
		}
		return signPublication(ctx, client, key, to, data, sidecar, chain, prior)
	}
	if url == "" {
		return nil, errors.New("new publication requires a Prepared URL")
	}
	base := strings.TrimRight(url, "/") + "/batches/" + id.Hex()
	prepared, err := readPreparedManifest(ctx, base, id, index, observation.Network)
	if err != nil {
		return nil, err
	}
	position := frozenPosition{to, id, index, prepared.BlobVersionedHashes[index : index+1]}
	receipt, winner, err := position.findRegistration(ctx, client, nil)
	if err != nil {
		return nil, err
	}
	observation.PreparedAt = prepared.PreparedAt
	observation.BatchBlobCount = len(prepared.BlobVersionedHashes)
	observation.BatchHashes = prepared.BlobVersionedHashes
	observation.BlobHashes = position.hashes
	observation.reconcile(receipt)
	if winner != nil {
		return winner, nil
	}
	sidecar, data, err := readPublication(ctx, base, prepared, index)
	if err != nil {
		return nil, err
	}
	return signPublication(ctx, client, key, to, data, sidecar, chain, nil)
}

func signedPublication(store ethdb.KeyValueReader, key []byte) (*types.Transaction, error) {
	raw, err := store.Get(key)
	if err != nil {
		return nil, err
	}
	tx := new(types.Transaction)
	if err = tx.UnmarshalBinary(raw); err != nil {
		return nil, err
	}
	return tx, nil
}

func canonicalReceipt(ctx context.Context, client *ethclient.Client, hash common.Hash) (*types.Receipt, error) {
	receipt, err := client.TransactionReceipt(ctx, hash)
	if errors.Is(err, ethereum.NotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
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
		if receipt == nil || receipt.BlockHash != entry.BlockHash {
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

func signedRegistration(ctx context.Context, store ethdb.KeyValueReader, client *ethclient.Client, tx *types.Transaction, id common.Hash, index uint32, versions []common.Hash) (*types.Transaction, *types.Receipt, error) {
	contract, err := registryABI()
	if err != nil {
		return nil, nil, err
	}
	event := contract.Events["DAPublished"]
	if len(versions) == 0 {
		versions = []common.Hash{tx.Hash()}
	}
	for _, hash := range slices.Backward(versions) {
		receipt, err := canonicalReceipt(ctx, client, hash)
		if err != nil {
			return nil, nil, err
		}
		if receipt == nil {
			continue
		}
		ok, err := (frozenPosition{*tx.To(), id, index, tx.BlobHashes()}).registeredReceipt(event, receipt, tx.BlobHashes())
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		version := tx
		if hash != tx.Hash() {
			version, err = signedPublication(store, hash.Bytes())
			if err != nil {
				return nil, nil, err
			}
		}
		return version, receipt, nil
	}
	return nil, nil, nil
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
			data, sourceErr = get(ctx, fmt.Sprintf("%s/blobs/%d", base, i), len(blobs[i]))
			if sourceErr == nil {
				blobs[i], sourceErr = dastore.DecodeBlob(data, hash)
			}
		default:
			sourceErr = errNotAvailable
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
