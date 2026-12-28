package protocol

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// KeyRevealAuthStatement uses the common signing context with the request
// sequence in Entity and the winning PayloadCommitment in ObjectID. Its
// digest is the native request PoP digest.
type KeyRevealAuthStatement struct {
	Context       AuthStatement
	RequestID     common.Hash
	Algorithm     uint16
	PoPCommitment Hash
	Outcome       KeyRevealOutcome
}

func (s KeyRevealAuthStatement) Commitment() KeyRevealCommitment {
	return KeyRevealCommitment{Sequence: s.Context.Entity, Algorithm: s.Algorithm, KeyID: s.Context.KeyID, PoPCommitment: s.PoPCommitment}
}

// MatchPreimages checks the original bytes needed for this particular
// outcome. The verifier must independently establish the outcome itself.
func (s KeyRevealAuthStatement) MatchPreimages(sidecar *KeyRevealSidecar) bool {
	if sidecar == nil || sidecar.Reveal != s.Commitment() {
		return false
	}
	network := NetworkInstanceID(s.Context.Instance)
	switch s.Outcome {
	case KeyRevealInvalidPublicKey:
		return sidecar.matchesKey(network)
	case KeyRevealValid, KeyRevealInvalidPoP:
		return sidecar.MatchPreimages(network)
	default:
		return false
	}
}

// CheckKeyRevealWitnessCount returns the obligations for a complete Record.
// The caller still authenticates each witness against its obligation.
func (r PublicReplay) CheckKeyRevealWitnessCount(count int) ([]KeyRevealAuthStatement, error) {
	statements, err := r.KeyRevealAuthStatements()
	if err != nil {
		return nil, err
	}
	if len(statements) != count {
		return nil, errors.New("signed record contains an incorrect key reveal witness count")
	}
	return statements, nil
}

// VerifyKeyRevealWitnesses authenticates a complete set of stored witnesses,
// including the declared failure outcome for a penalized reveal.
func (r PublicReplay) VerifyKeyRevealWitnesses(policy SignaturePolicy, network NetworkInstanceID, witnesses []KeyRevealSidecar) error {
	pops, err := r.CheckKeyRevealWitnessCount(len(witnesses))
	if err != nil {
		return err
	}
	for i, pop := range pops {
		outcome, err := policy.VerifyKeyRevealWitness(network, pop.Commitment(), pop.Context.Digest, &witnesses[i])
		if err != nil {
			return err
		}
		if outcome != pop.Outcome {
			return errors.New("key reveal witness differs from committed outcome")
		}
	}
	return nil
}

// KeyRevealAuthStatements derives the declared signature obligations. The State
// relation must independently authenticate the request, candidate and first
// fault against the parent. Only matching preimages can prove these outcomes.
func (r PublicReplay) KeyRevealAuthStatements() ([]KeyRevealAuthStatement, error) {
	var entries []KeyRevealCommitment
	switch r.Kind() {
	case Normal:
		var input CandidateInput
		if err := UnmarshalSSZ(&input, r.tail); err != nil {
			return nil, err
		}
		entries = input.KeyReveals
	case InvalidPayload:
		if len(r.tail) != 0 {
			if err := UnmarshalSSZ(&entries, r.tail); err != nil {
				return nil, err
			}
		}
	case NoReveal:
		return nil, nil
	default:
		return nil, errProduction
	}
	if v, ok := r.body.ValidatorBuild(); ok {
		return r.revealStatements(v.Payload, entries)
	}
	a, _ := r.body.Auction()
	return r.revealStatements(a.Winner.Bid.Payload, entries)
}
func (r PublicReplay) revealStatements(payload Hash, entries []KeyRevealCommitment) ([]KeyRevealAuthStatement, error) {
	decision := r.body.Decision()
	fault, err := decision.KeyRevealFault()
	if err != nil {
		return nil, err
	}
	count := len(entries)
	faultOutcome := KeyRevealValid
	if fault != nil {
		switch fault.Stage {
		case KeyRevealFaultPublicKey:
			faultOutcome = KeyRevealInvalidPublicKey
		case KeyRevealFaultPoP:
			faultOutcome = KeyRevealInvalidPoP
		}
	}
	if count == 0 {
		return nil, nil
	}
	o := r.body.BuildContext()
	context := AuthStatement{
		Instance: o.NetworkInstanceID, Height: o.Height,
		ParentID: o.Parent.BlockID, ParentRoot: o.Parent.ConsensusRoot, Attempt: r.body.Attempt(),
		Purpose: KeyRevealPoPSigning, ObjectID: payload,
	}
	list := make([]KeyRevealAuthStatement, 0, count)
	for i, entry := range entries {
		outcome := KeyRevealValid
		if i == count-1 {
			outcome = faultOutcome
		}
		request := HubRequest{Instance: o.NetworkInstanceID, Sequence: entry.Sequence, KeyID: entry.KeyID}
		context.Entity, context.KeyID = entry.Sequence, entry.KeyID
		context.Digest = SignDigest(request.ProofDigest(RequestHubAddress()))
		list = append(list, KeyRevealAuthStatement{
			Context: context, RequestID: request.ID(RequestHubAddress()), Algorithm: entry.Algorithm,
			PoPCommitment: entry.PoPCommitment, Outcome: outcome,
		})
	}
	return list, nil
}
