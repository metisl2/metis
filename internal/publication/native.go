package publication

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/settlementview"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

var ErrSignatureAuthPending = errors.New("SIGNATURE_AUTH_PENDING")

type RegistryEvidence struct {
	Finality l1source.Evidence
	Registry checkpoint.RegistryOpening
}

func ReadNativeOpening(dir string, id, cp common.Hash) (Index, error) {
	var empty Index
	reg, err := jsonfile.Read[RegistryEvidence](filepath.Join(dir, cp.Hex()+".registry.json"))
	if err != nil {
		return empty, err
	}
	index := Index{Finality: reg.Finality, Registry: reg.Registry, AcceptedID: id, RegisteredID: cp}
	index.Registration, err = jsonfile.Read[checkpoint.Registration](filepath.Join(dir, cp.Hex()+".registration.json"))
	if err != nil {
		return empty, err
	}
	index.Target, err = jsonfile.Read[checkpoint.AcceptedEvidence](filepath.Join(dir, id.Hex()+"."+cp.Hex()+".evidence.json"))
	if err != nil {
		return empty, err
	}
	return index, nil
}

// NativeOpening is the local L1 evidence for one AcceptedID. The ordered
// manifests open the commitment directly. A peer never supplies the route.
type NativeOpening struct {
	Route settlementview.Identity
	Index Index
}

// CheckRecord also applies when an observer has no approved proof program.
// Authentication of L1 settlement facts is independent of replay permission.
func (o *NativeOpening) CheckRecord(image *genesis.Image, instance common.Hash, f protocol.FinalizedRange) (Route, error) {
	if o == nil || o.Route.Instance != instance || o.Index.RegisteredID != f.RegisteredID || o.Index.AcceptedID != f.ID || o.Index.Registration.HistoryVersion != f.HistoryVersion {
		return Route{}, errors.New("missing or mismatched finalized opening")
	}
	r, err := approveRoute(o.Route, image)
	if err != nil {
		return Route{}, err
	}
	_, accepted, err := o.Index.VerifyTarget(image.SourceAuthority(), r)
	if err != nil {
		return Route{}, err
	}
	if accepted.BlockAnchor != f.Head || f.Outbox == nil || accepted.Outbox != *f.Outbox || accepted.ProofConfigHash != f.ProofConfigHash || accepted.BatchCommitment != f.BatchCommitment {
		return Route{}, errors.New("finalized record differs from authenticated opening")
	}
	return r, nil
}

// VerifyReplay returns the additional signer authority, if any. Callers
// must still verify Codec 1 History and every ordered replay commitment.
func (o *NativeOpening) VerifyReplay(image *genesis.Image, instance common.Hash, f protocol.FinalizedRange, first da.BatchManifest) (bool, error) {
	r, err := o.CheckRecord(image, instance, f)
	if err != nil {
		return false, err
	}
	return r.replayPolicy(image, f, first)
}

// CheckReplayPolicy is a scheduling hint from the local release. It never
// authenticates an opening or authorizes installation.
func (o *NativeOpening) CheckReplayPolicy(image *genesis.Image, f protocol.FinalizedRange, first da.BatchManifest) (bool, error) {
	if o == nil {
		return false, ErrSignatureAuthPending
	}
	r, err := approveRoute(o.Route, image)
	if err != nil {
		return false, err
	}
	return r.replayPolicy(image, f, first)
}

func (r Route) replayPolicy(image *genesis.Image, f protocol.FinalizedRange, first da.BatchManifest) (bool, error) {
	approve, err := recoveryApproval(r)
	if err != nil {
		return false, err
	}
	p := programAt(image, f.ProofConfigHash, first)
	switch p.policy(approve) {
	case observer:
		return false, nil
	case signer:
		return true, nil
	default:
		return false, fmt.Errorf("%w: no approved historical program for finalized range", ErrSignatureAuthPending)
	}
}
