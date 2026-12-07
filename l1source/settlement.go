package l1source

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

type settlementBeaconBlock struct {
	Version    string
	Optimistic *bool `json:"execution_optimistic"`
	Data       struct {
		Message struct {
			Slot uint64 `json:"slot,string"`
			Body struct {
				Payload struct {
					BlockHash common.Hash `json:"block_hash"`
				} `json:"execution_payload"`
				Bid struct {
					Message struct {
						ParentHash common.Hash `json:"parent_block_hash"`
						BlockHash  common.Hash `json:"block_hash"`
					}
				} `json:"signed_execution_payload_bid"`
			}
		}
	}
}

func (r Reference) settlementBlock(ctx context.Context, id string, authority Authority) (settlementBeaconBlock, error) {
	var block settlementBeaconBlock
	if err := r.beacon(ctx, "/eth/v2/beacon/blocks/"+id, &block); err != nil {
		return block, err
	}
	if block.Optimistic == nil || *block.Optimistic {
		return block, fmt.Errorf("%w: Beacon block is not fully executed", ErrReferencePending)
	}
	epoch := block.Data.Message.Slot / authority.Preset.SlotsPerEpoch()
	want := "fulu"
	if epoch >= authority.GloasEpoch {
		want = "gloas"
	}
	if epoch < authority.FuluEpoch || !strings.EqualFold(block.Version, want) {
		return block, errors.New("unexpected settlement Beacon fork")
	}
	return block, nil
}

// SettlementHead binds a pair's canonical or Safe EL view to its fully executed CL.
// In Gloas a signed bid identifies a prospective payload; the bid commits its
// already executed parent even when the envelope for the bid has not arrived.
func (r Reference) SettlementHead(ctx context.Context, el *ethclient.Client, authority Authority, safe bool) (*types.Header, error) {
	if err := r.checkSettlementGenesis(ctx, el, authority); err != nil {
		return nil, err
	}
	id := "head"
	if safe {
		root, err := r.justifiedRoot(ctx)
		if err != nil {
			return nil, err
		}
		id = root
	}
	block, err := r.settlementBlock(ctx, id, authority)
	if err != nil {
		return nil, err
	}
	body := block.Data.Message.Body
	hash := body.Payload.BlockHash
	if strings.EqualFold(block.Version, "gloas") {
		hash = body.Bid.Message.ParentHash
	}
	if hash == (common.Hash{}) {
		return nil, fmt.Errorf("%w: missing Beacon execution block", ErrReferencePending)
	}
	header, err := referenceHeader(ctx, el, hash)
	if err != nil {
		return nil, err
	}
	canonical, err := referenceHeaderAt(ctx, el, header.Number.Uint64())
	if err != nil {
		return nil, err
	}
	if canonical.Hash() != hash {
		return nil, fmt.Errorf("%w: CL and EL settlement heads differ", ErrReferencePending)
	}
	header = canonical
	if !safe {
		return header, nil
	}
	end, err := referenceCall(ctx, func(ctx context.Context) (*types.Header, error) {
		return el.HeaderByNumber(ctx, big.NewInt(int64(rpc.SafeBlockNumber)))
	})
	if err != nil {
		return nil, err
	}
	if end.Number.Cmp(header.Number) > 0 {
		return header, nil
	}
	canonical, err = referenceHeaderAt(ctx, el, end.Number.Uint64())
	if err != nil {
		return nil, err
	}
	if canonical.Hash() != end.Hash() {
		return nil, fmt.Errorf("%w: EL Safe is not canonical", ErrReferencePending)
	}
	return end, nil
}

func (r Reference) checkSettlementGenesis(ctx context.Context, el *ethclient.Client, authority Authority) error {
	genesis, err := referenceHeaderAt(ctx, el, 0)
	if err != nil {
		return err
	}
	var beaconGenesis struct {
		Data struct {
			Time       uint64      `json:"genesis_time,string"`
			Validators common.Hash `json:"genesis_validators_root"`
		}
	}
	if err := r.beacon(ctx, "/eth/v1/beacon/genesis", &beaconGenesis); err != nil {
		return err
	}
	if genesis.Hash() != authority.Genesis || beaconGenesis.Data.Time != authority.BeaconGenesis.Time || beaconGenesis.Data.Validators != authority.BeaconGenesis.Validators {
		return errors.New("wrong Ethereum CL/EL settlement genesis")
	}
	return nil
}

func (r Reference) justifiedRoot(ctx context.Context) (string, error) {
	var checkpoints struct {
		Optimistic *bool `json:"execution_optimistic"`
		Data       struct {
			Justified struct{ Root common.Hash } `json:"current_justified"`
		}
	}
	if err := r.beacon(ctx, "/eth/v1/beacon/states/head/finality_checkpoints", &checkpoints); err != nil {
		return "", err
	}
	if checkpoints.Optimistic == nil || *checkpoints.Optimistic || checkpoints.Data.Justified.Root == (common.Hash{}) {
		return "", fmt.Errorf("%w: Beacon justified view unavailable", ErrReferencePending)
	}
	return checkpoints.Data.Justified.Root.Hex(), nil
}

// SettlementBlob opens one carrier position from a canonical Beacon block.
// The caller verifies the returned bytes against the transaction's versioned hash.
func (r Reference) SettlementBlob(ctx context.Context, authority Authority, header *types.Header, position int) (kzg4844.Blob, error) {
	var blob kzg4844.Blob
	if header.Time < authority.BeaconGenesis.Time || authority.SlotSeconds == 0 {
		return blob, fmt.Errorf("%w: invalid carrier timestamp", ErrInvalidSettlementBlob)
	}
	slot := (header.Time - authority.BeaconGenesis.Time) / authority.SlotSeconds
	var beaconHeader struct {
		Optimistic *bool `json:"execution_optimistic"`
		Data       struct {
			Canonical bool
			Root      common.Hash
		}
	}
	if err := r.beacon(ctx, "/eth/v1/beacon/headers/"+strconv.FormatUint(slot, 10), &beaconHeader); err != nil {
		return blob, err
	}
	if beaconHeader.Optimistic == nil || *beaconHeader.Optimistic || !beaconHeader.Data.Canonical || beaconHeader.Data.Root == (common.Hash{}) {
		return blob, fmt.Errorf("%w: Beacon carrier is not canonical and fully executed", ErrInvalidSettlementBlob)
	}
	root := beaconHeader.Data.Root.Hex()
	block, err := r.settlementBlock(ctx, root, authority)
	if err != nil {
		return blob, err
	}
	hash := block.Data.Message.Body.Payload.BlockHash
	if strings.EqualFold(block.Version, "gloas") {
		hash = block.Data.Message.Body.Bid.Message.BlockHash
	}
	if block.Data.Message.Slot != slot || hash != header.Hash() {
		return blob, fmt.Errorf("%w: Beacon carrier differs from the L1 publication", ErrInvalidSettlementBlob)
	}
	var blobs struct{ Data []hexutil.Bytes }
	if err := r.beacon(ctx, "/eth/v1/beacon/blobs/"+root+"?indices="+strconv.Itoa(position), &blobs); err != nil {
		return blob, err
	}
	// Some full nodes ignore the optional indices query and return all blobs.
	if len(blobs.Data) > 1 && position < len(blobs.Data) {
		blobs.Data = blobs.Data[position : position+1]
	}
	if len(blobs.Data) != 1 {
		return blob, errors.New("requested Beacon blob is unavailable")
	}
	if len(blobs.Data[0]) != len(blob) {
		return blob, fmt.Errorf("%w: wrong Beacon blob length", ErrInvalidSettlementBlob)
	}
	copy(blob[:], blobs.Data[0])
	return blob, nil
}

// ErrInvalidSettlementBlob distinguishes an invalid carrier from an unavailable one.
var ErrInvalidSettlementBlob = errors.New("invalid settlement Blob carrier")
