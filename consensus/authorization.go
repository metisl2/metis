package consensus

import (
	"bytes"
	"errors"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

// verifyPublicAuction authenticates a public observation against the expected Open
// and the source input committed by its installed parent.
func (n Round) verifyPublicAuction(a *protocol.PublicAuction, parent []byte) error {
	if a.Recovery.KeyRevealFault != nil {
		return protocol.ErrKeyRevealFaultLocator
	}
	if len(a.Plan) != 2*len(parent) || !bytes.HasPrefix(a.Plan, parent) {
		return errors.New("public plan differs from parent input")
	}
	publication, err := genesis.AnchorInputRoot(a.Plan[len(parent):])
	if err != nil {
		return err
	}
	o, err := Open(n.Head, n.Native.ValidatorKey, n.Image, n.Chain.CurrentHeader(), publication, a.Open.OpenTime, a.Open.Attempt)
	if err != nil {
		return err
	}
	if o != a.Open {
		return errors.New("public Open differs from plan or parent context")
	}
	if err = verifyRoundSignature(n, protocol.OpenSigning, &o, a.OpenSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	if a.Winner == nil {
		if a.Selection != (protocol.Selection{}) || len(a.SelectionSignature) != 0 || a.Recovery.DecisionRecoveryRound != 0 || a.Recovery.ActualRecoveryNotice != nil {
			return errors.New("selection without winning bid")
		}
		return nil
	}
	r := protocol.Record{Open: o, Winner: *a.Winner, Selection: a.Selection, Body: protocol.ResultBody{Recovery: a.Recovery}}
	if err = n.validateWinner(&r); err != nil {
		return err
	}
	if err = n.VerifySelection(&r); err != nil {
		return err
	}
	if err = verifyRoundSignature(n, protocol.SelectionSigning, &r.Selection, a.SelectionSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	_, _, err = n.RevealWindow(&r)
	return err
}

// ObservePublicAuction authenticates the incoming snapshot before comparing it
// with the last accepted observation at this height.
func (n *Auction) ObservePublicAuction(prior, incoming *protocol.PublicAuction, parent []byte) error {
	if err := n.verifyPublicAuction(incoming, parent); err != nil {
		return err
	}
	if prior == nil {
		return nil
	}
	if conflictingAuctions(prior, incoming) {
		if err := n.verifyPublicAuction(prior, parent); err != nil {
			return err
		}
		evidence, err := protocol.MarshalSSZ(&[2]protocol.PublicAuction{*prior, *incoming})
		if err != nil {
			return err
		}
		return n.HaltOnConflict(evidence)
	}
	round := incoming.Recovery.DecisionRecoveryRound
	if incoming.Open.Attempt < prior.Open.Attempt || incoming.Open.Attempt == prior.Open.Attempt && round > 0 && round < prior.Recovery.DecisionRecoveryRound {
		return errors.New("superseded auction")
	}
	return nil
}

func conflictingAuctions(a, b *protocol.PublicAuction) bool {
	if a.Open.Attempt > b.Open.Attempt {
		a, b = b, a
	}
	switch {
	case a.Open.Attempt < b.Open.Attempt:
		// Only an attempt closed without selection may be retried.
		return a.Winner != nil
	case a.Open != b.Open:
		return true
	case a.Winner != nil && b.Winner != nil && a.Selection != b.Selection:
		return true
	default:
		return conflictingNotices(a.Recovery, b.Recovery)
	}
}

// CheckAuctionResult is called after independent witness replay authenticated
// the final record and the caller authenticated any public observation. A result
// in an older round conflicts with a later signed notice for the same Selection.
func (n *Auction) CheckAuctionResult(r *protocol.Record, signer *rolesigner.Signer, observed *protocol.PublicAuction) error {
	if observed != nil {
		result := protocol.PublicAuction{Open: r.Open, Winner: &r.Winner, Selection: r.Selection, Recovery: r.Body.Recovery}
		if conflictingAuctions(observed, &result) || observed.Recovery.DecisionRecoveryRound > result.Recovery.DecisionRecoveryRound {
			raw, err := protocol.MarshalSSZ(&struct {
				Observed protocol.PublicAuction
				Result   protocol.Record
			}{*observed, *r})
			if err != nil {
				return err
			}
			return n.HaltOnConflict(raw)
		}
	}
	if signer == nil {
		return nil
	}
	if n.Halted {
		return ErrSafetyHalt
	}
	return signer.CheckResultAuthorization(r, signer.Key().Record(protocol.NetworkInstanceID(n.Image.ConsensusProfile().Instance)) == n.Native.ValidatorKey, func(latest *protocol.DeliveryAuthorization) error {
		if latest.Selected.Selection == r.Selection && !conflictingNotices(latest.Recovery, r.Body.Recovery) &&
			latest.Recovery.DecisionRecoveryRound <= r.Body.Recovery.DecisionRecoveryRound {
			return nil
		}
		raw, err := protocol.MarshalSSZ(&struct {
			Observed protocol.DeliveryAuthorization
			Result   protocol.Record
		}{*latest, *r})
		if err != nil {
			return err
		}
		return n.HaltOnConflict(raw)
	})
}

func conflictingNotices(a, b protocol.DecisionRecovery) bool {
	x, y := a.ActualRecoveryNotice, b.ActualRecoveryNotice
	return x != nil && y != nil && x.Notice.SelectionID == y.Notice.SelectionID &&
		x.Notice.RecoveryRound == y.Notice.RecoveryRound && x.Notice != y.Notice
}

// checkWindow compares the original signed objects. Different encodings of the
// same signed message do not establish a validator conflict.
func (n *Auction) checkWindow(prior, current *protocol.DeliveryAuthorization) error {
	if prior.Selected.Selection != current.Selected.Selection || conflictingNotices(prior.Recovery, current.Recovery) {
		evidence, err := protocol.MarshalSSZ(&[2]protocol.DeliveryAuthorization{*prior, *current})
		if err != nil {
			return err
		}
		return n.HaltOnConflict(evidence)
	}
	return nil
}

// AcceptWindow records an authenticated selection and recovery notice before
// delivery. Later rounds supersede earlier ones for the same selection.
func (n *Auction) AcceptWindow(s *rolesigner.Signer, r *protocol.AuctionRecord) error {
	current := protocol.DeliveryAuthorization{Open: protocol.SignedOpen{Open: r.Open, Signature: r.OpenSignature}, Selected: r.SignedSelection(), Recovery: r.Body.Recovery}
	highest, err := s.RememberAuthorization(r.Open.Height, &current, n.checkWindow)
	if err != nil {
		return err
	}
	if current.Recovery.DecisionRecoveryRound < highest {
		return ErrSupersededDelivery
	}
	return nil
}

var ErrSupersededDelivery = errors.New("superseded delivery authorization")

func (n Round) authenticateDelivery(r *protocol.AuctionRecord) error {
	if r.Body.Recovery.KeyRevealFault != nil {
		return protocol.ErrKeyRevealFaultLocator
	}
	if err := verifyRoundSignature(n, protocol.OpenSigning, &r.Open, r.OpenSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	if err := verifyRoundSignature(n, protocol.SelectionSigning, &r.Selection, r.SelectionSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	_, err := n.DecisionBody(&r.Record)
	return err
}
