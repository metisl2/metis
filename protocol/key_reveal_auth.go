package protocol

import (
	"bytes"
	"errors"
	"fmt"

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
func (r *ReplayRecord) CheckKeyRevealWitnessCount(count int) ([]KeyRevealAuthStatement, error) {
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
func (r *ReplayRecord) VerifyKeyRevealWitnesses(policy SignaturePolicy, network NetworkInstanceID, witnesses []KeyRevealSidecar) error {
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
func (r *ReplayRecord) KeyRevealAuthStatements() ([]KeyRevealAuthStatement, error) {
	if r.PublicOnly() {
		if err := r.CheckInvalidProjection(MinTransactions); err != nil {
			return nil, err
		}
		a, _ := r.Auction()
		return r.revealStatements(a.Winner.Bid.Payload)
	}
	payload, err := r.CheckPayload()
	if err != nil {
		return nil, err
	}
	return r.revealStatements(payload)
}

func (r *ReplayRecord) revealStatements(payload Hash) ([]KeyRevealAuthStatement, error) {
	decision := r.Decision()
	switch {
	case CommitResult(r.Header.Kind) == NoReveal && decision.Predicate == 0 && len(r.OriginalInput) == 0,
		CommitResult(r.Header.Kind) == InvalidPayload && decision.Predicate == InvalidCandidateSSZPredicate:
		return nil, nil
	case CommitResult(r.Header.Kind) == Normal && decision.Predicate == 0,
		CommitResult(r.Header.Kind) == InvalidPayload && decision.InvalidPayloadPredicate():
	default:
		return nil, errors.New("result differs from key reveal authentication schema")
	}
	var input CandidateInput
	if r.PublicOnly() {
		if len(r.invalidTail) > 0 {
			if err := UnmarshalSSZ(&input.KeyReveals, r.invalidTail); err != nil {
				return nil, err
			}
		}
	} else {
		if err := UnmarshalSSZ(&input, r.OriginalInput); err != nil {
			return nil, fmt.Errorf("key reveal authentication candidate: %w", err)
		}
		canonical, err := MarshalSSZ(&input)
		if err != nil || !bytes.Equal(canonical, r.OriginalInput) {
			return nil, errors.New("noncanonical key reveal authentication candidate")
		}
	}
	fault, err := decision.KeyRevealFault()
	if err != nil {
		return nil, err
	}
	if decision.Predicate == InvalidTransactionCountPredicate {
		return nil, nil
	}
	count := len(input.KeyReveals)
	faultOutcome := KeyRevealValid
	if fault != nil {
		if !r.PublicOnly() && int(fault.Index) >= count {
			return nil, ErrKeyRevealFaultLocator
		}
		count = fault.WitnessCount()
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
	o := r.BuildContext()
	context := AuthStatement{
		Instance: o.NetworkInstanceID, Height: o.Height,
		ParentID: o.Parent.BlockID, ParentRoot: o.Parent.ConsensusRoot, Attempt: r.Attempt(),
		Purpose: KeyRevealPoPSigning, ObjectID: payload,
	}
	list := make([]KeyRevealAuthStatement, 0, count)
	for i, entry := range input.KeyReveals[:count] {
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
