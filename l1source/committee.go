package l1source

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"slices"

	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/beacon/merkle"
	"github.com/ethereum/go-ethereum/beacon/params"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	bls "github.com/protolambda/bls12-381-util"
)

type syncAggregate struct {
	Signers   hexutil.Bytes       `json:"sync_committee_bits"`
	Signature phase0.BLSSignature `json:"sync_committee_signature"`
}

func (s *syncAggregate) quorum(p Preset) bool {
	if s == nil || len(s.Signers)*8 != p.committeeSize() {
		return false
	}
	count := 0
	for _, b := range s.Signers {
		count += bits.OnesCount8(b)
	}
	return count*3 >= 2*p.committeeSize()
}

func (p Preset) committeeProof(c *altair.SyncCommittee, root common.Hash, index uint64, branch proofBranch) error {
	if c == nil || len(c.Pubkeys) != p.committeeSize() {
		return errors.New("wrong sync committee size")
	}
	d, err := p.SSZ()
	if err != nil {
		return err
	}
	leaf, err := d.HashTreeRoot(c)
	if err != nil {
		return err
	}
	return merkle.VerifyNormalizedProof(root, index, merkle.Values(branch), merkle.Value(leaf))
}

// LightClientAuthority pins the Gloas bootstrap and signing version.
type LightClientAuthority struct {
	Checkpoint  common.Hash
	ForkVersion hexutil.Bytes
}

type bootstrap struct {
	Version string `json:"version"`
	Data    struct {
		Header struct {
			Beacon BeaconHeader `json:"beacon"`
		} `json:"header"`
		Committee *altair.SyncCommittee `json:"current_sync_committee"`
		Branch    proofBranch           `json:"current_sync_committee_branch"`
	} `json:"data"`
}

func (a Authority) verifyCommittee(c Evidence) error {
	lc := a.LightClient
	b := c.Bootstrap.Data
	d := c.Light.Data
	if !slices.Equal(lc.ForkVersion, developmentGloasVersion[:]) || c.Bootstrap.Version != gloas || b.Committee == nil || b.Header.Beacon.Hash() != lc.Checkpoint || d.Finalized.Beacon.Slot < b.Header.Beacon.Slot || (d.Finalized.Beacon.Slot == b.Header.Beacon.Slot && d.Finalized.Beacon != b.Header.Beacon) {
		return errors.New("wrong trusted light client bootstrap")
	}
	cfg := &params.ChainConfig{GenesisTime: a.BeaconGenesis.Time, GenesisValidatorsRoot: a.BeaconGenesis.Validators, Checkpoint: lc.Checkpoint}
	cfg.AddFork("GLOAS", 0, lc.ForkVersion)
	if err := a.Preset.committeeProof(b.Committee, b.Header.Beacon.StateRoot, params.StateIndexSyncCommittee(gloas), b.Branch); err != nil {
		return err
	}
	keys := b.Committee
	period := a.Preset.period(b.Header.Beacon.Slot)
	for _, raw := range c.Updates {
		if period >= a.Preset.period(d.SignatureSlot) {
			break
		}
		next, err := a.nextCommittee(cfg, keys, raw, period, d.SignatureSlot)
		if err != nil {
			return err
		}
		keys = next
		period++
	}
	if period != a.Preset.period(d.SignatureSlot) {
		return fmt.Errorf("missing serialized sync committee #%d", a.Preset.period(d.SignatureSlot))
	}
	if !d.Aggregate.quorum(a.Preset) || d.SignatureSlot <= d.Attested.Beacon.Slot {
		return errors.New("invalid finality signature participation or slot")
	}
	if _, err := d.Attested.executedHash(c.Light.Version); err != nil {
		return err
	}
	if !a.verifySignature(cfg, keys, d.Attested.Beacon, d.SignatureSlot, d.Aggregate) {
		return errors.New("invalid Beacon finality signature")
	}
	return nil
}

// Sync committee signatures use the domain at signature_slot - 1.
func (a Authority) verifySignature(cfg *params.ChainConfig, keys *altair.SyncCommittee, h BeaconHeader, slot uint64, aggregate *syncAggregate) bool {
	root, err := cfg.Forks.SigningRoot((slot-1)/a.Preset.SlotsPerEpoch(), h.Hash())
	if err != nil {
		return false
	}
	var sig bls.Signature
	if err := sig.Deserialize((*[96]byte)(&aggregate.Signature)); err != nil {
		return false
	}
	var signers []*bls.Pubkey
	for i, raw := range keys.Pubkeys {
		key := new(bls.Pubkey)
		if err := key.Deserialize((*[48]byte)(&raw)); err != nil {
			return false
		}
		if aggregate.Signers[i/8]&(1<<(i%8)) != 0 {
			signers = append(signers, key)
		}
	}
	var total bls.Pubkey
	return total.Deserialize((*[48]byte)(&keys.AggregatePubkey)) == nil && bls.FastAggregateVerify(signers, root[:], &sig)
}

func (a Authority) nextCommittee(cfg *params.ChainConfig, keys *altair.SyncCommittee, raw json.RawMessage, period, target uint64) (*altair.SyncCommittee, error) {
	var u struct {
		Version string
		Data    struct {
			Attested      *lightHeader          `json:"attested_header"`
			Finalized     *lightHeader          `json:"finalized_header"`
			SignatureSlot uint64                `json:"signature_slot,string"`
			Aggregate     *syncAggregate        `json:"sync_aggregate"`
			Next          *altair.SyncCommittee `json:"next_sync_committee"`
			Branch        proofBranch           `json:"next_sync_committee_branch"`
			Finality      proofBranch           `json:"finality_branch"`
		}
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil, err
	}
	d := u.Data
	if d.Attested == nil || d.Finalized == nil {
		return nil, errors.New("missing committee update header")
	}
	h, f := d.Attested.Beacon, d.Finalized.Beacon
	if u.Version != gloas || a.Preset.period(h.Slot) != period || d.SignatureSlot <= h.Slot || d.SignatureSlot > target || !d.Aggregate.quorum(a.Preset) || f.Slot > h.Slot {
		return nil, errors.New("invalid historical committee transition")
	}
	if a.Preset.period(d.SignatureSlot) != period {
		return nil, errors.New("signature slot and signed header are from different periods")
	}
	if a.Preset.period(f.Slot) != period {
		return nil, errors.New("finalized header is from different period")
	}
	if err := merkle.VerifyNormalizedProof(h.StateRoot, params.StateIndexFinalBlock(gloas), merkle.Values(d.Finality), merkle.Value(f.Hash())); err != nil {
		return nil, fmt.Errorf("invalid finalized header proof: %w", err)
	}
	if err := a.Preset.committeeProof(d.Next, h.StateRoot, params.StateIndexNextSyncCommittee(gloas), d.Branch); err != nil {
		return nil, fmt.Errorf("invalid next sync committee proof: %w", err)
	}
	if !a.verifySignature(cfg, keys, h, d.SignatureSlot, d.Aggregate) {
		return nil, errors.New("invalid committee update")
	}
	return d.Next, nil
}
