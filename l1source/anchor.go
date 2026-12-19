package l1source

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"math/bits"

	"github.com/ethereum/go-ethereum/beacon/merkle"
	beaconparams "github.com/ethereum/go-ethereum/beacon/params"
	beacon "github.com/ethereum/go-ethereum/beacon/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/protocol"
)

const (
	L1ChainID                  = 754157
	developmentSlotSeconds     = 3
	fastDevelopmentSlotSeconds = 2
)

type Authority struct {
	Preset        Preset `json:"preset,omitempty"`
	Chain         *params.ChainConfig
	Genesis       common.Hash
	BeaconGenesis struct {
		Time       uint64      `json:"genesis_time,string"`
		Validators common.Hash `json:"genesis_validators_root"`
	}
	SlotSeconds uint64
	FuluEpoch   uint64 `json:",string"`
	GloasEpoch  uint64 `json:",string"`

	LightClient *LightClientAuthority `json:",omitempty"`
}

// The Beacon API encodes integers as decimal strings. geth accepts that form
// but marshals its header integers as JSON numbers.
type BeaconHeader struct{ beacon.Header }

func (h BeaconHeader) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Slot     uint64      `json:"slot,string"`
		Proposer uint64      `json:"proposer_index,string"`
		Parent   common.Hash `json:"parent_root"`
		State    common.Hash `json:"state_root"`
		Body     common.Hash `json:"body_root"`
	}{h.Slot, h.ProposerIndex, h.ParentRoot, h.StateRoot, h.BodyRoot})
}

type proofBranch []merkle.Value

func (branch proofBranch) MarshalJSON() ([]byte, error) {
	hashes := make([]common.Hash, len(branch))
	for i, node := range branch {
		hashes[i] = common.Hash(node)
	}
	return json.Marshal(hashes)
}

type lightHeader struct {
	Beacon             BeaconHeader    `json:"beacon"`
	Execution          json.RawMessage `json:"execution,omitempty"`
	ExecutionBlockHash *common.Hash    `json:"execution_block_hash,omitempty"`
	Branch             proofBranch     `json:"execution_branch"`
}

const (
	fulu  = "fulu"
	gloas = "gloas"
)

func (a Authority) fork(slot uint64) string {
	if slot/a.Preset.SlotsPerEpoch() >= a.GloasEpoch {
		return gloas
	}
	return fulu
}

// Historical headers may be upgraded into the later light-client container.
func (a Authority) supportsWire(version string, slot uint64) bool {
	return version == a.fork(slot) || (version == gloas && a.GloasEpoch != math.MaxUint64)
}

func (a Authority) forkVersion(slot uint64) [4]byte {
	if a.fork(slot) == gloas {
		return developmentGloasVersion
	}
	return developmentFuluVersion
}

func (h lightHeader) executionProof(wire string) (beacon.ExecutionProof, error) {
	switch wire {
	case gloas:
		if h.ExecutionBlockHash == nil || len(h.Execution) != 0 || len(h.Branch) != bits.Len64(beaconparams.BodyIndexExecBlockHashGloas)-1 {
			return nil, errors.New("invalid Gloas execution proof")
		}
		return &beacon.GloasExecutionProof{ExecutionBlockHash: *h.ExecutionBlockHash, Branch: merkle.Values(h.Branch)}, nil
	case fulu:
		if h.ExecutionBlockHash != nil {
			return nil, errors.New("wrong execution proof format")
		}
		header, err := beacon.ExecutionHeaderFromJSON(fulu, h.Execution)
		if err != nil {
			return nil, err
		}
		return &beacon.LegacyHeaderProof{PayloadHeader: header, Branch: merkle.Values(h.Branch)}, nil
	default:
		return nil, errors.New("unknown execution proof fork")
	}
}

func (h lightHeader) executedHash(wire, historical string) (common.Hash, error) {
	proof, err := h.executionProof(wire)
	if err != nil {
		return common.Hash{}, err
	}
	return proof.BlockHash(), proof.Validate(h.Beacon.BodyRoot, historical)
}

type Candidate struct {
	Light struct {
		Version string `json:"version"`

		Data struct {
			Attested      lightHeader    `json:"attested_header"`
			Finalized     lightHeader    `json:"finalized_header"`
			Branch        proofBranch    `json:"finality_branch"`
			Aggregate     *syncAggregate `json:"sync_aggregate,omitempty"`
			SignatureSlot uint64         `json:"signature_slot,string,omitempty"`
		} `json:"data"`
	} `json:"light"`
	Header *types.Header `json:"header"`
}

type Anchor struct {
	AuthenticationVersion                   common.Hash
	Observation, Finality, Execution, State common.Hash
	Number, Time, BeaconSlot                uint64
	BaseFee, BlobFee                        *big.Int
	ForkVersion                             [4]byte
}

func (a Authority) validate() error {
	if a.LightClient == nil {
		return errors.New("trusted Beacon checkpoint required")
	}
	if !a.Preset.Valid() || a.Chain == nil || a.Chain.ChainID == nil || a.Chain.ChainID.Cmp(big.NewInt(L1ChainID)) != 0 || a.Genesis == (common.Hash{}) || a.BeaconGenesis.Validators == (common.Hash{}) || a.FuluEpoch != 0 ||
		(a.SlotSeconds != developmentSlotSeconds && a.SlotSeconds != fastDevelopmentSlotSeconds) {
		return errors.New("unsupported authority profile")
	}
	if err := a.Chain.CheckConfigForkOrder(); err != nil {
		return err
	}
	if !a.Chain.IsOsaka(common.Big0, a.BeaconGenesis.Time) {
		return errors.New("expected Osaka execution at Fulu genesis")
	}
	if a.GloasEpoch != math.MaxUint64 {
		epochSeconds := a.SlotSeconds * a.Preset.SlotsPerEpoch()
		if a.GloasEpoch == 0 || a.GloasEpoch > (math.MaxUint64-a.BeaconGenesis.Time)/epochSeconds || a.Chain.AmsterdamTime == nil || *a.Chain.AmsterdamTime != a.BeaconGenesis.Time+a.GloasEpoch*epochSeconds || !bytes.Equal(a.LightClient.GloasVersion, developmentGloasVersion[:]) {
			return errors.New("inconsistent Gloas and Amsterdam schedule")
		}
	} else if a.Chain.AmsterdamTime != nil {
		return errors.New("execution upgrade without Gloas")
	}
	return nil
}

// Authenticate binds the complete execution header to a signed finalized Beacon
// header rooted at the caller's independent Fulu checkpoint.
func Authenticate(a Authority, c Evidence) (Anchor, error) {
	var out Anchor
	if err := a.validate(); err != nil {
		return out, err
	}
	if c.ExecutionGenesis == nil || c.ExecutionGenesis.Number == nil || c.ExecutionGenesis.Number.Sign() != 0 || c.ExecutionGenesis.Hash() != a.Genesis {
		return out, errors.New("execution genesis differs from selected Ethereum network")
	}
	d := c.Light.Data
	observed, finalized := d.Attested.Beacon, d.Finalized.Beacon
	if !a.supportsWire(c.Light.Version, observed.Slot) || observed.Slot < finalized.Slot {
		return out, errors.New("wrong fork or observation")
	}
	if err := a.verifyCommittee(c); err != nil {
		return out, err
	}
	if err := merkle.VerifyNormalizedProof(observed.StateRoot, beaconparams.StateIndexFinalBlock(a.fork(observed.Slot)), merkle.Values(d.Branch), merkle.Value(finalized.Hash())); err != nil {
		return out, err
	}
	execution, err := d.Finalized.executedHash(c.Light.Version, a.fork(finalized.Slot))
	if err != nil {
		return out, err
	}
	h := c.Header
	if h == nil || h.Number == nil || !h.Number.IsUint64() || h.Difficulty == nil || h.BaseFee == nil || h.ExcessBlobGas == nil || h.Hash() != execution {
		return out, errors.New("execution header differs from executed finalized payload")
	}
	if err := a.validateExecutionFork(h, finalized.Slot); err != nil {
		return out, err
	}
	if eip4844.MaxBlobsPerBlock(a.Chain, h.Time) == 0 {
		return out, errors.New("missing historical blob schedule")
	}
	blobFee := eip4844.CalcBlobFee(a.Chain, h)
	if h.BaseFee.BitLen() > 256 || blobFee.BitLen() > 256 {
		return out, errors.New("historical fee exceeds uint256")
	}
	return Anchor{
		AuthenticationVersion: common.Hash(protocol.V1Rules().AuthenticationVersion),
		Observation:           observed.Hash(), Finality: finalized.Hash(), BeaconSlot: finalized.Slot, ForkVersion: a.forkVersion(finalized.Slot),
		Execution: execution, State: h.Root, Number: h.Number.Uint64(), Time: h.Time, BaseFee: new(big.Int).Set(h.BaseFee), BlobFee: blobFee,
	}, nil
}

var (
	developmentFuluVersion  = [4]byte{0x06, 0x0b, 0x81, 0xed}
	developmentGloasVersion = [4]byte{0x07, 0x0b, 0x81, 0xed}
)

type Evidence struct {
	Candidate
	ExecutionGenesis *types.Header     `json:"executionGenesis"`
	Bootstrap        bootstrap         `json:"bootstrap"`
	Updates          []json.RawMessage `json:"updates"`
}

// A Gloas body selects an earlier execution slot, including the last Osaka
// payload at the fork boundary. EL fields are governed by that payload's time.
func (a Authority) validateExecutionFork(h *types.Header, finalizedSlot uint64) error {
	if h.Time < a.BeaconGenesis.Time {
		return errors.New("execution timestamp before genesis")
	}
	elapsed := h.Time - a.BeaconGenesis.Time
	slot := elapsed / a.SlotSeconds
	if elapsed%a.SlotSeconds != 0 || (a.fork(finalizedSlot) == fulu && slot != finalizedSlot) || (a.fork(finalizedSlot) == gloas && slot >= finalizedSlot) {
		return errors.New("execution timestamp differs from historical fork")
	}
	amsterdam := a.Chain.IsAmsterdam(h.Number, h.Time)
	if !a.Chain.IsOsaka(h.Number, h.Time) || (h.BlockAccessListHash != nil) != amsterdam || (h.SlotNumber != nil) != amsterdam || (amsterdam && *h.SlotNumber != slot) {
		return errors.New("execution fork differs from header")
	}
	return nil
}
