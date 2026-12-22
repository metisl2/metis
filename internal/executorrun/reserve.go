// Principal incidents are shared by all working accounts on a target deployment.
package executorrun

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble/v2"
	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/executor/scheduler"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/abimethod"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol/bridge"
	"github.com/metisl2/metis/txmanager"
)

var checkedRouteSelector = abimethod.Selector("checkedRoute((bytes32,uint32,uint8,uint256,address,address))")

type reserveIncident struct {
	Block               common.Hash
	Required, Available *big.Int
	Messages            []scheduler.Message
}

func incidentKey(msg scheduler.Message) []byte {
	key := append([]byte("incident/"), msg.SourceDomain[:]...)
	key = append(key, msg.Asset.AssetId[:]...)
	return binary.BigEndian.AppendUint32(key, msg.Asset.MappingVersion)
}

func (w *worker) incidents() (*pebble.DB, error) {
	if w.cfg.ReserveDirectory == "" {
		return nil, errors.New("missing target reserve incident directory")
	}
	dir := filepath.Join(w.cfg.ReserveDirectory, w.cfg.Domain.Genesis.Hex(), w.cfg.Dispatcher.Hex())
	if w.preview {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return nil, nil // No incidents have been recorded for this deployment.
		} else if err != nil {
			return nil, err
		}
	}
	return pebble.Open(dir, &pebble.Options{ReadOnly: w.preview})
}

func (w *worker) nativeRelease(ctx context.Context, view txmanager.View, msg scheduler.Message) (bool, error) {
	registry, reserve := genesis.AssetReserveAddresses()
	// DecodeMessage already verified the canonical static AssetTransfer tuple.
	data := append(checkedRouteSelector[:], msg.Payload...)
	block := view.Block.Hash()
	raw, err := w.client.CallContractAtHash(ctx, ethereum.CallMsg{To: &registry, Data: data}, block)
	if e, ok := errors.AsType[rpc.Error](err); ok && e.ErrorCode() == 3 {
		return false, fmt.Errorf("%w: asset mapping: %w", errWaiting, err)
	}
	if err != nil {
		return false, err
	}
	if len(raw) != 7*common.HashLength {
		return false, errors.New("invalid target asset mapping")
	}
	if common.BytesToAddress(raw[32:64]) != reserve {
		return false, nil
	}
	version := common.BigToHash(new(big.Int).SetUint64(uint64(msg.Asset.MappingVersion)))
	preparation := crypto.Keccak256Hash(crypto.Keccak256([]byte("METIS_ASSET_RECEIVE_PREPARED_V1")), msg.SourceDomain[:], msg.Asset.AssetId[:], version[:])
	prepared, err := w.client.StorageAtHash(ctx, w.cfg.Dispatcher, preparation, block)
	if err != nil {
		return false, err
	}
	if common.BytesToHash(raw[:32]) == (common.Hash{}) || common.BytesToHash(prepared) != common.BytesToHash(raw[:32]) {
		return false, fmt.Errorf("%w: native asset mapping has no matching receive preparation", errWaiting)
	}
	retired, err := w.dispatcherAt(view.Block.Hash()).RetiredBefore(ctx, msg.Asset, msg.SourceNonce)
	return !retired, err
}

func (w *worker) checkReserves(ctx context.Context, view txmanager.View, messages []scheduler.Message) error {
	releases, required, err := w.releaseRequirements(ctx, view, messages)
	if err != nil {
		return err
	}
	if len(releases) == 0 {
		return nil
	}
	db, err := w.incidents()
	if err != nil {
		return err
	}
	if db != nil {
		defer func() { _ = db.Close() }()
		for _, msg := range releases {
			_, closer, err := db.Get(incidentKey(msg))
			if err == nil {
				_ = closer.Close()
				return fmt.Errorf("%w: reserve quarantined for %s version %d", errWaiting, msg.Asset.AssetId, msg.Asset.MappingVersion)
			}
			if !errors.Is(err, pebble.ErrNotFound) {
				return err
			}
		}
	}
	_, reserve := genesis.AssetReserveAddresses()
	balance, err := w.client.BalanceAtHash(ctx, reserve, view.Block.Hash())
	if err != nil {
		return err
	}
	if balance.Cmp(required) >= 0 {
		return nil
	}
	shortfall := fmt.Errorf("%w: insufficient native reserve", errWaiting)
	if w.preview {
		return shortfall
	}
	event := reserveIncident{view.Block.Hash(), required, balance, releases}
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	batch := db.NewBatch()
	defer func() { _ = batch.Close() }()
	for _, msg := range releases {
		if err = batch.Set(incidentKey(msg), raw, nil); err != nil {
			return err
		}
	}
	if err = batch.Commit(pebble.Sync); err != nil {
		return err
	}
	log.Printf("reserve incident block=%s required=%s available=%s messages=%v", event.Block, required, balance, messageIDs(releases))
	return shortfall
}

// ListReserves prints the durable incident records as JSON lines.
func ListReserves(out io.Writer, file string) error {
	return withIncidents(file, func(_ *worker, db *pebble.DB) error {
		it, err := db.NewIter(nil)
		if err != nil {
			return err
		}
		defer func() { _ = it.Close() }()
		enc := json.NewEncoder(out)
		for it.First(); it.Valid(); it.Next() {
			if err = enc.Encode(struct {
				Key      string
				Incident json.RawMessage
			}{fmt.Sprintf("%x", it.Key()), it.Value()}); err != nil {
				return err
			}
		}
		return it.Error()
	})
}

func RecoverReserve(ctx context.Context, file, key string) error {
	return withIncidents(file, func(w *worker, db *pebble.DB) error {
		return w.recoverIncident(ctx, db, key)
	})
}

func withIncidents(file string, action func(*worker, *pebble.DB) error) error {
	cfg, err := jsonfile.Read[scheduler.Configuration](file)
	if err != nil {
		return err
	}
	w := worker{cfg: cfg}
	db, err := w.incidents()
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return action(&w, db)
}

func (w *worker) recoverIncident(ctx context.Context, db *pebble.DB, encodedKey string) error {
	key, err := hex.DecodeString(encodedKey)
	if err != nil {
		return err
	}
	raw, closer, err := db.Get(key)
	if err != nil {
		return err
	}
	var incident reserveIncident
	err = json.Unmarshal(raw, &incident)
	_ = closer.Close()
	if err != nil {
		return err
	}
	w.client, err = ethclient.DialContext(ctx, w.cfg.RPC)
	if err != nil {
		return err
	}
	defer w.client.Close()
	view, err := w.recoveryHead(ctx)
	if err != nil {
		return err
	}
	required, err := w.remainingPrincipal(ctx, view, incident.Messages)
	if err != nil {
		return err
	}
	_, reserve := genesis.AssetReserveAddresses()
	balance, err := w.client.BalanceAtHash(ctx, reserve, view.Block.Hash())
	if err != nil {
		return err
	}
	if balance.Cmp(required) < 0 {
		return fmt.Errorf("reserve still insufficient: need %s, available %s", required, balance)
	}
	_, current, err := w.head(ctx)
	if err != nil {
		return err
	}
	if current.Block.Hash() != view.Block.Hash() {
		return errors.New("target head changed during reserve recovery")
	}
	return db.Delete(key, pebble.Sync)
}

func (w *worker) recoveryHead(ctx context.Context) (txmanager.View, error) {
	cfg := w.cfg
	chain, err := w.client.ChainID(ctx)
	if err != nil {
		return txmanager.View{}, err
	}
	origin, err := w.client.HeaderByNumber(ctx, new(big.Int).SetUint64(cfg.Domain.GenesisHeight))
	if err != nil {
		return txmanager.View{}, err
	}
	if cfg.Domain.ChainID == nil || chain.Cmp(cfg.Domain.ChainID) != 0 || origin.Hash() != cfg.Domain.Genesis {
		return txmanager.View{}, errors.New("wrong target chain")
	}
	_, view, err := w.head(ctx)
	if err != nil {
		return txmanager.View{}, err
	}
	code, err := w.client.CodeAtHash(ctx, cfg.Dispatcher, view.Block.Hash())
	if err != nil {
		return txmanager.View{}, err
	}
	if crypto.Keccak256Hash(code) != cfg.DispatcherCodeHash {
		return txmanager.View{}, errors.New("target dispatcher changed")
	}

	return view, nil
}

func (w *worker) remainingPrincipal(ctx context.Context, view txmanager.View, messages []scheduler.Message) (*big.Int, error) {
	required := new(big.Int)
	for _, msg := range messages {
		outcome, err := w.dispatcherAt(view.Block.Hash()).MessageStatus(ctx, msg.ID)
		if err != nil {
			return nil, err
		}
		if outcome.IsTerminal() {
			continue
		}
		active, err := w.nativeRelease(ctx, view, msg)
		if err != nil {
			return nil, err
		}
		if active {
			required.Add(required, msg.Asset.Amount)
		}
	}
	return required, nil
}

func (w *worker) releaseRequirements(ctx context.Context, view txmanager.View, messages []scheduler.Message) ([]scheduler.Message, *big.Int, error) {
	var releases []scheduler.Message
	required := new(big.Int)
	seen := make(map[common.Hash]bool)
	for _, msg := range messages {
		if msg.MessageType != bridge.AssetTransferKind || seen[msg.ID] {
			continue
		}
		seen[msg.ID] = true
		active, err := w.nativeRelease(ctx, view, msg)
		if err != nil {
			return nil, nil, err
		}
		if active {
			releases = append(releases, msg)
			required.Add(required, msg.Asset.Amount)
		}
	}
	return releases, required, nil
}
