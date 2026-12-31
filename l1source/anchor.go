package l1source

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"reflect"

	"github.com/ethereum/go-ethereum/beacon/merkle"
	beaconparams "github.com/ethereum/go-ethereum/beacon/params"
	beacon "github.com/ethereum/go-ethereum/beacon/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/protocol"
)

const (
	// Hoodi is the sole checkpoint-only network. Execution genesis is an
	// identity commitment, never an eligible historical execution payload.
	HoodiGloasEpoch            = 143616
	HoodiGloasSlot             = HoodiGloasEpoch * beaconparams.EpochLength
	HoodiSlotSeconds           = 12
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
	LightClient *LightClientAuthority `json:",omitempty"`
}

// Normalize only the five network-file names that differ from the archive.
// Keep the original nested JSON for the pinned Hoodi profile check.
func (a *Authority) UnmarshalJSON(raw []byte) error {
	var wire map[string]jsontext.Value
	if err := jsonv2.Unmarshal(raw, &wire); err != nil {
		return err
	}
	for name, exported := range map[string]string{
		"chain": "Chain", "genesis": "Genesis", "beaconGenesis": "BeaconGenesis",
		"slotSeconds": "SlotSeconds", "lightClient": "LightClient",
	} {
		if value, ok := wire[name]; ok {
			if _, duplicate := wire[exported]; duplicate {
				return fmt.Errorf("duplicate authority field %q", name)
			}
			wire[exported] = value
			delete(wire, name)
		}
	}
	normalized, err := json.Marshal(wire)
	if err != nil {
		return err
	}
	type authority Authority
	var decoded authority
	if err := jsonv2.Unmarshal(normalized, &decoded, json.DefaultOptionsV1(),
		jsonv2.MatchCaseInsensitiveNames(false), jsontext.AllowDuplicateNames(false),
		jsonv2.RejectUnknownMembers(true), jsonv2.WithUnmarshalers(authorityValues)); err != nil {
		return err
	}
	if decoded.LightClient != nil && len(decoded.LightClient.ForkVersion) != 4 {
		return fmt.Errorf("light client fork version is %d bytes, want 4", len(decoded.LightClient.ForkVersion))
	}

	if decoded.Genesis == params.HoodiGenesisHash {
		// The pinned Hoodi objects must also match on the wire. Typed
		// decoding alone drops extra nulls and normalizes address and time strings.
		if !matchesReencodedJSON(wire["Chain"], decoded.Chain) || !matchesReencodedJSON(wire["BeaconGenesis"], decoded.BeaconGenesis) {
			return errors.New("wrong Hoodi network profile")
		}
	}
	*a = Authority(decoded)
	return nil
}

func matchesReencodedJSON[T any](wire jsontext.Value, decoded T) bool {
	raw, err := json.Marshal(decoded)
	canonical := jsontext.Value(raw)
	return err == nil && wire.Canonicalize() == nil && canonical.Canonicalize() == nil && bytes.Equal(wire, canonical)
}

// geth stores heights and total difficulty in big.Int and Blob counts in
// int. Both types lose the sign of -0, which is not an unsigned JSON integer.
var authorityValues = jsonv2.JoinUnmarshalers(
	jsonv2.UnmarshalFunc(decodeAuthorityValue),
	jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, count *int) error {
		raw, err := d.ReadValue()
		if err != nil {
			return err
		}
		if bytes.Equal(raw, []byte("-0")) {
			return fmt.Errorf("invalid %s: negative zero", d.StackPointer())
		}
		if err := json.Unmarshal(raw, count); err != nil {
			return fmt.Errorf("%s: %w", d.StackPointer(), err)
		}
		return nil
	}),
)

func decodeAuthorityValue(raw []byte, dst json.Unmarshaler) error {
	if err := dst.UnmarshalJSON(raw); err != nil {
		return err
	}
	switch v := dst.(type) {
	case *big.Int:
		if raw[0] == '-' || !v.IsUint64() {
			return errors.New("invalid unsigned execution parameter")
		}
	case *common.Hash, *common.Address, *hexutil.Bytes:
		if !bytes.HasPrefix(raw, []byte(`"0x`)) {
			return errors.New("invalid hex prefix")
		}
	}
	return nil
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

const gloas = "gloas"

func (h lightHeader) executionProof(wire string) (*beacon.GloasExecutionProof, error) {
	if wire != gloas || h.ExecutionBlockHash == nil || len(h.Execution) != 0 || len(h.Branch) != bits.Len64(beaconparams.BodyIndexExecBlockHashGloas)-1 {
		return nil, errors.New("invalid Gloas execution proof")
	}
	return &beacon.GloasExecutionProof{ExecutionBlockHash: *h.ExecutionBlockHash, Branch: merkle.Values(h.Branch)}, nil
}

func (h lightHeader) executedHash(wire string) (common.Hash, error) {
	proof, err := h.executionProof(wire)
	if err != nil {
		return common.Hash{}, err
	}
	return proof.BlockHash(), proof.Validate(h.Beacon.BodyRoot, gloas)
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
	if a.Genesis == params.HoodiGenesisHash {
		cl := beaconparams.HoodiLightConfig
		if a.Preset != Mainnet || a.SlotSeconds != HoodiSlotSeconds ||
			a.BeaconGenesis.Time != cl.GenesisTime || a.BeaconGenesis.Validators != cl.GenesisValidatorsRoot ||
			!reflect.DeepEqual(a.Chain, params.HoodiChainConfig) {
			return errors.New("wrong Hoodi network profile")
		}
		return nil
	}
	if !a.Preset.Valid() || a.Chain == nil || a.Chain.ChainID == nil || a.Chain.ChainID.Cmp(big.NewInt(L1ChainID)) != 0 || a.Genesis == (common.Hash{}) || a.BeaconGenesis.Validators == (common.Hash{}) ||
		(a.SlotSeconds != developmentSlotSeconds && a.SlotSeconds != fastDevelopmentSlotSeconds) {
		return errors.New("unsupported authority profile")
	}
	// geth compares adjacent forks before checking mutual exclusion. A
	// timestamp here can hide an inversion between the surrounding blocks,
	// and configuring both fields can dereference a nil timestamp.
	if a.Chain.EIP170Time != nil {
		if a.Chain.EIP170Block != nil {
			return errors.New("eip170Block and eip170Time are mutually exclusive")
		}
		if prev, next := a.Chain.EIP158Block, a.Chain.ByzantiumBlock; prev != nil && next != nil && prev.Cmp(next) > 0 {
			return errors.New("unsupported fork ordering: eip158Block after byzantiumBlock")
		}
	}
	if err := a.Chain.CheckConfigForkOrder(); err != nil {
		return err
	}
	if !a.Chain.IsOsaka(common.Big0, 0) || !a.Chain.IsAmsterdam(common.Big0, 0) {
		return errors.New("expected Amsterdam at genesis")
	}
	return nil
}

// Authenticate binds the complete execution header to a signed finalized Beacon
// header rooted at the caller's independent Gloas checkpoint.
func Authenticate(a Authority, c Evidence) (Anchor, error) {
	var out Anchor
	if err := a.validate(); err != nil {
		return out, err
	}
	if c.ExecutionGenesis == nil || c.ExecutionGenesis.Number == nil || c.ExecutionGenesis.Number.Sign() != 0 || c.ExecutionGenesis.Hash() != a.Genesis ||
		(a.Genesis != params.HoodiGenesisHash && (c.ExecutionGenesis.Time != a.BeaconGenesis.Time ||
			c.ExecutionGenesis.SlotNumber == nil || *c.ExecutionGenesis.SlotNumber != 0 || c.ExecutionGenesis.BlockAccessListHash == nil)) {
		return out, errors.New("execution genesis differs from selected Ethereum network")
	}
	d := c.Light.Data
	observed, finalized := d.Attested.Beacon, d.Finalized.Beacon
	if c.Light.Version != gloas || observed.Slot < finalized.Slot {
		return out, errors.New("wrong fork or observation")
	}
	if err := a.verifyCommittee(c); err != nil {
		return out, err
	}
	if err := merkle.VerifyNormalizedProof(observed.StateRoot, beaconparams.StateIndexFinalBlock(gloas), merkle.Values(d.Branch), merkle.Value(finalized.Hash())); err != nil {
		return out, err
	}
	execution, err := d.Finalized.executedHash(c.Light.Version)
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
		Observation:           observed.Hash(), Finality: finalized.Hash(), BeaconSlot: finalized.Slot, ForkVersion: [4]byte(a.LightClient.ForkVersion),
		Execution: execution, State: h.Root, Number: h.Number.Uint64(), Time: h.Time, BaseFee: new(big.Int).Set(h.BaseFee), BlobFee: blobFee,
	}, nil
}

var developmentGloasVersion = [4]byte{0x07, 0x0b, 0x81, 0xed}

type Evidence struct {
	Candidate
	ExecutionGenesis *types.Header     `json:"executionGenesis"`
	Bootstrap        bootstrap         `json:"bootstrap"`
	Updates          []json.RawMessage `json:"updates"`
}

// A Gloas bid authenticates the executed parent, possibly across skipped slots.
func (a Authority) validateExecutionFork(h *types.Header, beaconSlot uint64) error {
	if err := a.checkExecutionSlot(h.Time, beaconSlot); err != nil {
		return err
	}
	elapsed := h.Time - a.BeaconGenesis.Time
	if h.BlockAccessListHash == nil || h.SlotNumber == nil || *h.SlotNumber != elapsed/a.SlotSeconds {
		return errors.New("execution fork differs from header")
	}
	return nil
}

// CheckAnchorSlot checks the supported network's Gloas endpoint relation.
// Authentication of the payload and finality belongs to the evidence verifier.
func (a Authority) CheckAnchorSlot(timestamp, beaconSlot uint64, fork [4]byte) error {
	if a.LightClient == nil || len(a.LightClient.ForkVersion) != len(fork) || fork != [4]byte(a.LightClient.ForkVersion) {
		return errors.New("anchor fork differs from Beacon schedule")
	}
	return a.checkExecutionSlot(timestamp, beaconSlot)
}

func (a Authority) checkExecutionSlot(timestamp, beaconSlot uint64) error {
	if timestamp < a.BeaconGenesis.Time {
		return errors.New("execution timestamp before genesis")
	}
	elapsed := timestamp - a.BeaconGenesis.Time
	if a.SlotSeconds == 0 || elapsed%a.SlotSeconds != 0 || elapsed/a.SlotSeconds >= beaconSlot {
		return errors.New("execution timestamp must match an earlier Beacon slot")
	}
	if a.Genesis == params.HoodiGenesisHash && elapsed/a.SlotSeconds < HoodiGloasSlot {
		return errors.New("execution parent precedes Hoodi Amsterdam")
	}
	return nil
}
