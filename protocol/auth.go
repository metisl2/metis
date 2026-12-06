package protocol

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// AuthStatement is derived in source order from one canonical height.
type AuthStatement struct {
	Instance, Profile      common.Hash
	Height                 uint64
	ParentID, ParentRoot   common.Hash
	Attempt, RecoveryRound uint64
	Purpose                SigningPurpose
	Entity                 uint64 // zero for validator
	KeyID, ObjectID        Hash
	Digest                 SignDigest
}

func (r *ReplayRecord) AuthStatements(domain BlockIDDomain) ([]AuthStatement, error) {
	if len(r.Bids) == 0 || len(r.Bids) > MaxSequencers {
		return nil, errors.New("invalid replay bid count")
	}
	o := &r.Open
	base := AuthStatement{Instance: o.Instance, Profile: o.ProtocolProfile, Height: o.Height, ParentID: o.Parent.BlockID, ParentRoot: o.Parent.ConsensusRoot, Attempt: o.Attempt, KeyID: o.ValidatorKeyID}
	list := make([]AuthStatement, 0, len(r.Bids)+4)
	add := func(p SigningPurpose, entity uint64, key, id Hash, root common.Hash, round uint64) {
		statement := base
		statement.Purpose, statement.Entity, statement.KeyID, statement.ObjectID, statement.RecoveryRound = p, entity, key, id, round
		statement.Digest = DeriveSignDigest(HeaderRoot(root), BlockSigningDomain(objectDomain(p.String())))
		list = append(list, statement)
	}
	openRoot, err := HashTreeRoot(o)
	if err != nil {
		return nil, err
	}
	add(OpenSigning, 0, o.ValidatorKeyID, Hash(domainID("METIS_OPEN_ID", openRoot[:])), openRoot, 0)
	for i := range r.Bids {
		b := &r.Bids[i].Bid
		root, err := HashTreeRoot(b)
		if err != nil {
			return nil, err
		}
		add(BidSigning, b.SequencerIndex, b.SequencerKeyID, Hash(domainID("METIS_BID_ID", root[:])), root, 0)
	}
	root, err := HashTreeRoot(&r.Selection)
	if err != nil {
		return nil, err
	}
	add(SelectionSigning, 0, o.ValidatorKeyID, Hash(domainID("METIS_SELECTION_ID", root[:])), root, 0)
	round := r.Body.DecisionRecoveryRound
	if round != 0 {
		n, ok := r.Body.ActualRecoveryNotice.Data.(RecoveryNotice)
		if !ok || n.RecoveryRound != round || r.Body.ActualRecoveryNotice.Variant != 1 {
			return nil, ErrDecisionRecovery
		}
		root, err = HashTreeRoot(&n)
		if err != nil {
			return nil, err
		}
		id := hashRootWithDomain(Hash(root), objectDomain("METIS_RECOVERY_NOTICE_ID"))
		add(NoticeSigning, 0, o.ValidatorKeyID, id, root, round)
	} else if r.Body.ActualRecoveryNotice.Variant != 0 {
		return nil, ErrDecisionRecovery
	}
	root, err = HashTreeRoot(&r.Header)
	if err != nil {
		return nil, err
	}
	add(ResultSigning, 0, o.ValidatorKeyID, Hash(DeriveBlockID(HeaderRoot(root), domain)), root, round)
	return list, nil
}

// RawSignatures follows AuthStatements, including the winning bid exactly once.
func (r *Record) RawSignatures() []NativeSignature {
	signatures := []NativeSignature{r.OpenSignature, r.BidSignature}
	for _, b := range r.OtherBids {
		signatures = append(signatures, b.Signature)
	}
	signatures = append(signatures, r.SelectionSignature)
	if n := r.Body.Recovery.ActualRecoveryNotice; n != nil {
		signatures = append(signatures, NativeSignature(n.OriginalHeightValidatorSignature))
	}
	return append(signatures, r.Signature)
}

func (r *ReplayRecord) WithSignatures(sigs []NativeSignature) (*Record, error) {
	expected := len(r.Bids) + 3
	b := r.Body
	if b.DecisionRecoveryRound > 0 {
		expected++
	}
	if len(r.Bids) == 0 || len(r.Bids) > MaxSequencers || len(sigs) != expected {
		return nil, errors.New("incomplete raw signatures")
	}
	out := &Record{Open: r.Open, OpenSignature: sigs[0], Bid: r.Bids[0].Bid, Descriptor: r.Bids[0].Descriptor, BidSignature: sigs[1], Selection: r.Selection, SelectionSignature: sigs[len(r.Bids)+1], OriginalInput: r.OriginalInput, Header: r.Header, Signature: sigs[len(sigs)-1]}
	for i, bid := range r.Bids[1:] {
		out.OtherBids = append(out.OtherBids, SignedBid{Bid: bid.Bid, Descriptor: bid.Descriptor, Signature: sigs[i+2]}) // #nosec G602 -- validated count includes a signature for every bid.
	}
	out.Body = ResultBody{OpenRoot: b.OpenRoot, BidSetRoot: b.BidSetRoot, SelectionRoot: b.SelectionRoot, Payload: b.Payload, ExecutionHash: b.ExecutionHash, DAGasPrice: b.DAGasPrice, Predicate: b.Predicate}
	if b.DecisionRecoveryRound > 0 {
		n, ok := b.ActualRecoveryNotice.Data.(RecoveryNotice)
		if !ok || b.ActualRecoveryNotice.Variant != 1 || n.RecoveryRound != b.DecisionRecoveryRound {
			return nil, ErrDecisionRecovery
		}
		out.Body.Recovery = DecisionRecovery{b.DecisionRecoveryRound, &SignedRecoveryNotice{n, sigs[len(sigs)-2]}}
	} else if b.ActualRecoveryNotice.Variant != 0 {
		return nil, ErrDecisionRecovery
	}
	size, err := SizeSSZ(out)
	if err != nil {
		return nil, err
	}
	if size > MaxRecordBytes {
		return nil, errors.New("oversized reconstructed record")
	}

	return out, nil
}
