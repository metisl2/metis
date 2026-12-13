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

// KeyRevealAuthStatements derives the declared signature obligations. The State
// relation must independently authenticate the request, candidate and first
// fault against the parent. Only matching preimages can prove these outcomes.
func (r *ReplayRecord) KeyRevealAuthStatements() ([]KeyRevealAuthStatement, error) {
	switch {
	case CommitResult(r.Header.Kind) == NoReveal && r.Body.Predicate == 0 && len(r.OriginalInput) == 0,
		CommitResult(r.Header.Kind) == InvalidPayload && r.Body.Predicate == InvalidCandidateSSZPredicate:
		return nil, nil
	case CommitResult(r.Header.Kind) == Normal && r.Body.Predicate == 0,
		CommitResult(r.Header.Kind) == InvalidPayload && r.Body.Predicate == InvalidTransactionCountPredicate,
		CommitResult(r.Header.Kind) == InvalidPayload && (r.Body.Predicate == InvalidExecutionHashPredicate || r.Body.Predicate == InvalidExecutionBlockSizePredicate || r.Body.Predicate == InvalidKeyRevealPredicate):
	default:
		return nil, errors.New("result differs from key reveal authentication schema")
	}
	var input Input
	if err := UnmarshalSSZ(&input, r.OriginalInput); err != nil {
		return nil, fmt.Errorf("key reveal authentication candidate: %w", err)
	}
	canonical, err := MarshalSSZ(&input)
	if err != nil || !bytes.Equal(canonical, r.OriginalInput) {
		return nil, errors.New("noncanonical key reveal authentication candidate")
	}
	fault, err := r.Body.KeyRevealFault()
	if err != nil {
		return nil, err
	}
	if r.Body.Predicate == InvalidTransactionCountPredicate {
		return nil, nil
	}
	count := len(input.KeyReveals)
	faultOutcome := KeyRevealValid
	if fault != nil {
		if int(fault.Index) >= count {
			return nil, ErrKeyRevealFaultLocator
		}
		count = int(fault.Index)
		switch fault.Stage {
		case KeyRevealFaultPublicKey:
			faultOutcome = KeyRevealInvalidPublicKey
			count++
		case KeyRevealFaultPoP:
			faultOutcome = KeyRevealInvalidPoP
			count++
		}
	}
	if count == 0 {
		return nil, nil
	}
	bid := r.Winner.Bid
	descriptor := DescribeObject(CandidateObject, NativeSSZ, r.OriginalInput)
	if r.Winner.Descriptor != descriptor || bid.Payload != PayloadCommitment(Hash(bid.AuctionID), descriptor, nil) || common.Hash(bid.Payload) != r.Body.Payload {
		return nil, errors.New("unattributable key reveal authentication candidate")
	}
	o := &r.Open
	context := AuthStatement{
		Instance: o.Instance, Profile: o.ProtocolProfile, Height: o.Height,
		ParentID: o.Parent.BlockID, ParentRoot: o.Parent.ConsensusRoot, Attempt: o.Attempt,
		Purpose: KeyRevealPoPSigning, ObjectID: bid.Payload,
	}
	list := make([]KeyRevealAuthStatement, 0, count)
	for i, entry := range input.KeyReveals[:count] {
		outcome := KeyRevealValid
		if i == count-1 {
			outcome = faultOutcome
		}
		request := HubRequest{Instance: o.Instance, Sequence: entry.Sequence, KeyID: entry.KeyID}
		context.Entity, context.KeyID = entry.Sequence, entry.KeyID
		context.Digest = SignDigest(request.ProofDigest(RequestHubAddress()))
		list = append(list, KeyRevealAuthStatement{
			Context: context, RequestID: request.ID(RequestHubAddress()), Algorithm: entry.Algorithm,
			PoPCommitment: entry.PoPCommitment, Outcome: outcome,
		})
	}
	return list, nil
}
