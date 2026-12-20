package consensus

import (
	"bytes"
	"errors"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
)

// VerifyPublicAuction authenticates a public observation against the expected Open
// and the source input committed by its installed parent.
func (n Round) VerifyPublicAuction(a *protocol.PublicAuction, parent []byte) error {
	if len(a.Plan) != 2*len(parent) || !bytes.HasPrefix(a.Plan, parent) {
		return errors.New("public plan differs from parent input")
	}
	publication, err := genesis.AnchorInputRoot(a.Plan[len(parent):])
	if err != nil {
		return err
	}
	if publication != a.Open.PublicationPlan {
		return errors.New("public Open differs from plan or parent context")
	}
	if _, err := n.ValidateOpenEnvelope(a.Open); err != nil {
		return err
	}
	if err := verifyRoundSignature(n, a.Open.ExecutionTime, protocol.OpenSigning, &a.Open, a.OpenSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	if a.Winner == nil {
		if a.Selection != (protocol.Selection{}) || len(a.SelectionSignature) != 0 || a.Recovery.RecoveryRound != 0 || a.Recovery.Notice != nil {
			return errors.New("selection without winning bid")
		}
		return nil
	}
	r := protocol.Record{Open: a.Open, Winner: *a.Winner, Selection: a.Selection}
	if err := n.validateWinner(&r); err != nil {
		return err
	}
	if err := VerifySelection(a.Open, r.Winner.Bid, a.Selection); err != nil {
		return err
	}
	if err := verifyRoundSignature(n, r.Open.ExecutionTime, protocol.SelectionSigning, &r.Selection, a.SelectionSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	_, _, err = n.RevealWindow(&protocol.AuctionRecord{Record: r, Recovery: a.Recovery})
	return err
}

// ObservePublicAuction authenticates the incoming snapshot before comparing it
// with the last accepted observation at this height.
func (n *Auction) ObservePublicAuction(prior, incoming *protocol.PublicAuction, parent []byte) error {
	if err := n.VerifyPublicAuction(incoming, parent); err != nil {
		return err
	}
	if prior != nil && conflictingAuctions(prior, incoming) {
		if err := n.VerifyPublicAuction(prior, parent); err != nil {
			return err
		}
	}
	return n.CompareObservedAuctions(prior, incoming)
}

// CompareObservedAuctions compares two independently authenticated observations.
// A direct Open can precede its public plan and still binds the validator.
func (n *Auction) CompareObservedAuctions(prior, incoming *protocol.PublicAuction) error {
	if prior == nil {
		return nil
	}
	if conflictingAuctions(prior, incoming) {
		evidence, err := protocol.MarshalSSZ(&[2]protocol.PublicAuction{*prior, *incoming})
		if err != nil {
			return err
		}
		return n.HaltOnConflict(evidence)
	}
	round := incoming.Recovery.RecoveryRound
	if incoming.Open.Attempt < prior.Open.Attempt || incoming.Open.Attempt == prior.Open.Attempt && round > 0 && round < prior.Recovery.RecoveryRound {
		return ErrSupersededDelivery
	}
	return nil
}

func conflictingAuctions(a, b *protocol.PublicAuction) bool {
	return conflictingSelections(a.Open, b.Open, a.Selection, b.Selection) ||
		a.Selection != (protocol.Selection{}) && b.Selection != (protocol.Selection{}) && conflictingWindows(a.Open, a.Selection, a.Recovery, b.Recovery)
}

func conflictingSelections(a, b protocol.Open, selectedA, selectedB protocol.Selection) bool {
	switch {
	// Only an attempt closed without selection may be retried.
	case a.Attempt < b.Attempt:
		return selectedA != (protocol.Selection{})
	case a.Attempt > b.Attempt:
		return selectedB != (protocol.Selection{})
	case a != b:
		return true
	default:
		return selectedA != (protocol.Selection{}) && selectedB != (protocol.Selection{}) && selectedA != selectedB
	}
}

// CheckPreviouslyObservedSelection uses a retained Notice to reconcile an
// authenticated Open or Selection after the public inventory was cleared.
func (n *Auction) CheckPreviouslyObservedSelection(prior *protocol.DeliveryAuthorization, incoming *protocol.PublicAuction) error {
	if conflictingSelections(prior.Open.Open, incoming.Open, prior.Selected.Selection, incoming.Selection) {
		evidence, err := protocol.MarshalSSZ(&struct {
			Prior    protocol.DeliveryAuthorization
			Incoming protocol.PublicAuction
		}{*prior, *incoming})
		if err != nil {
			return err
		}
		return n.HaltOnConflict(evidence)
	}
	if incoming.Open.Attempt < prior.Open.Open.Attempt {
		return ErrSupersededDelivery
	}
	return nil
}

// ConflictsWithResult compares authenticated observations, including an
// earlier attempt that closed without selecting a winner.
func ConflictsWithResult(observed *protocol.PublicAuction, open protocol.Open, selected protocol.Selection, decision uint64) bool {
	return conflictingSelections(observed.Open, open, observed.Selection, selected) ||
		observed.Winner != nil && observed.Open == open && !protocol.CompatibleDecisionWindow(open, observed.Recovery.WindowStart(observed.Selection), decision)
}

// CheckAuctionResult is called after replay authenticated
// the final record and the caller authenticated any public observation. A result
// in an older round conflicts with a later signed notice for the same Selection.
func (n *Auction) CheckAuctionResult(r *protocol.Record, signer *rolesigner.Signer, observed *protocol.PublicAuction) error {
	if observed != nil {
		if r.Validator != nil || ConflictsWithResult(observed, r.Open, r.Selection, r.Decision.DecisionWindowStart) {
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
	return signer.CheckResultAuthorization(r, signer.Key().Record(protocol.NetworkInstanceID(n.Image.NetworkInstanceID())) == n.Native.ValidatorKey, func(latest *protocol.DeliveryAuthorization) error {
		return n.CheckAuthorizedResult(latest, r)
	}, n.HaltOnConflict)
}

func (n *Auction) CheckAuthorizedResult(a *protocol.DeliveryAuthorization, r *protocol.Record) error {
	if r.Validator == nil && a.Open.Open == r.Open && a.Selected.Selection == r.Selection &&
		protocol.CompatibleDecisionWindow(r.Open, a.Recovery.WindowStart(r.Selection), r.Decision.DecisionWindowStart) {
		return nil
	}
	raw, err := protocol.MarshalSSZ(&struct {
		Observed protocol.DeliveryAuthorization
		Result   protocol.Record
	}{*a, *r})
	if err != nil {
		return err
	}
	return n.HaltOnConflict(raw)
}

func conflictingWindows(open protocol.Open, selected protocol.Selection, a, b protocol.DeliveryRecovery) bool {
	if a.RecoveryRound == b.RecoveryRound {
		return a.Notice != nil && b.Notice != nil && a.Notice.Notice != b.Notice.Notice
	}
	if a.RecoveryRound > b.RecoveryRound {
		a, b = b, a
	}
	first, later := a.WindowStart(selected), b.WindowStart(selected)
	return first == later || !protocol.CompatibleDecisionWindow(open, first, later)
}

// CheckDeliveryAuthorization compares the original signed objects. Different encodings of the
// same signed message do not establish a validator conflict.
func (n *Auction) CheckDeliveryAuthorization(prior, current *protocol.DeliveryAuthorization) error {
	if err := n.Image.Schedule.CheckOpen(&prior.Open.Open); err != nil {
		return err
	}
	if prior.Open.Open != current.Open.Open || prior.Selected.Selection != current.Selected.Selection ||
		conflictingWindows(prior.Open.Open, prior.Selected.Selection, prior.Recovery, current.Recovery) {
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
	if n.AdmitDeliveryWindow != nil {
		if err := n.AdmitDeliveryWindow(r); err != nil {
			return err
		}
	}
	current := protocol.DeliveryAuthorization{Open: protocol.SignedOpen{Open: r.Open, Signature: r.OpenSignature}, Selected: r.SignedSelection(), Recovery: r.Recovery}
	highest, err := s.RememberAuthorization(r.Open.Height, &current, n.CheckDeliveryAuthorization)
	if err != nil {
		return err
	}
	if current.Recovery.RecoveryRound < highest {
		return ErrSupersededDelivery
	}
	return nil
}

var ErrSupersededDelivery = errors.New("superseded delivery authorization")

func (n Round) authenticateDelivery(r *protocol.AuctionRecord) error {
	if err := verifyRoundSignature(n, r.Open.ExecutionTime, protocol.OpenSigning, &r.Open, r.OpenSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	if err := verifyRoundSignature(n, r.Open.ExecutionTime, protocol.SelectionSigning, &r.Selection, r.SelectionSignature, n.Native.ValidatorKey); err != nil {
		return err
	}
	if _, err := n.DecisionBody(&r.Record); err != nil {
		return err
	}
	_, _, err := n.RevealWindow(r)
	return err
}
