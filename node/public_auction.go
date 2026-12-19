package node

import (
	"errors"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func (n *Node) publishAuction(r *protocol.AuctionRecord) {
	if n.OnPublicAuction == nil {
		return
	}
	plan, err := n.PublicPlan(r.Open.PublicationPlan)
	if err != nil {
		return
	}
	n.OnPublicAuction(r.PublicAuction(plan))
}

// VerifyPublicAuction authenticates an observation against the installed parent.
// Authenticating the plan commitment does not grant permission to use it for signing.
func (n *Node) VerifyPublicAuction(a *protocol.PublicAuction) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	parent, err := n.SourceInput(n.source.parentRoot)
	if err != nil {
		return err
	}
	return n.round().VerifyPublicAuction(a, parent)
}

func (n *Node) ObservePublicAuction(prior, incoming *protocol.PublicAuction) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	parent, err := n.SourceInput(n.source.parentRoot)
	if err != nil {
		return err
	}
	observed := n.auction().ObservePublicAuction(prior, incoming, parent)
	if observed != nil && !errors.Is(observed, consensus.ErrSupersededDelivery) {
		return observed
	}
	if incoming.Recovery.Notice == nil {
		latest, err := storage.LatestAuthorization(n.cl, incoming.Open.Height)
		if err != nil {
			return err
		}
		if latest != nil {
			if err := n.auction().CheckPreviouslyObservedSelection(latest, incoming); err != nil {
				return err
			}
		}
		return observed
	}
	highest, err := n.rememberPublicNotice(incoming)
	if err != nil {
		return err
	}
	if incoming.Recovery.RecoveryRound > 0 && incoming.Recovery.RecoveryRound < highest {
		return consensus.ErrSupersededDelivery
	}
	return observed
}

// ObserveInstalledAuction authenticates delayed live authorization at its
// historical parent before comparing it with the installed Result.
func (n *Node) ObserveInstalledAuction(a *protocol.PublicAuction) error {
	return n.observeInstalledAuction(a, nil)
}

// ObserveInstalledAuctionFrom also verifies a direct sender's historical route.
func (n *Node) ObserveInstalledAuctionFrom(a *protocol.PublicAuction, route protocol.SignedRoute, peer []byte, now uint64) error {
	return n.observeInstalledAuction(a, func(authority consensus.RouteAuthority) error {
		return authority.VerifyValidator(route, peer, now)
	})
}

func (n *Node) observeInstalledAuction(a *protocol.PublicAuction, verifyRoute func(consensus.RouteAuthority) error) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	r, err := n.authenticatedReplay(a.Open.Height, true)
	if err != nil {
		return err
	}
	if a.Open.Parent != r.Open.Parent {
		return errors.New("delayed Open differs from installed parent")
	}
	network := protocol.NetworkInstanceID(r.Open.NetworkInstanceID)
	key, err := protocol.ResolveHistoricalKey(network, r.Open.ValidatorKeyID, n.PublicKey)
	if err != nil {
		return err
	}
	ref := key.Record(network)
	if a.Open != r.Open {
		parent := n.GetHeader(r.Open.Parent.ExecutionHash, r.Open.Parent.E)
		open, err := consensus.Open(r.Open.Parent, ref, n.image, parent, a.Open.PublicationPlan, a.Open.OpenTime, a.Open.Attempt, r.Open.MaxCandidateBytes)
		if err != nil {
			return err
		}
		if open != a.Open {
			return errors.New("delayed Open differs from historical parent context")
		}
	}
	policy := n.image.Schedule.RulesAt(a.Open.ExecutionTime).Signing
	if verifyRoute != nil {
		if err := verifyRoute(consensus.RouteAuthority{
			Instance: r.Open.NetworkInstanceID, SignaturePolicy: policy, PublicKey: n.PublicKey,
			Validator: ref,
		}); err != nil {
			return err
		}
	}
	if err := verifyHistoricalAuction(a, policy, key); err != nil {
		return err
	}
	if !consensus.ConflictsWithResult(a, r.Open, r.Selection, r.Body.DecisionWindowStart) {
		if a.Recovery.Notice == nil {
			return nil
		}
		_, err := n.rememberPublicNotice(a)
		return err
	}
	result, err := n.Records().InstalledRecord(r.Open.Height)
	if errors.Is(err, storage.ErrSignedRecordUnavailable) {
		result, err = protocol.MarshalSSZ(&r)
	}
	if err != nil {
		return err
	}
	evidence, err := protocol.MarshalSSZ(&struct {
		Authorization protocol.DeliveryAuthorization
		Result        []byte `ssz-max:"12582912"`
	}{auctionAuthorization(a), result})
	if err != nil {
		return err
	}
	return n.haltOnConflict(evidence)
}

// Only the historical Validator's signed obligations are compared. The
// winning bid opens the Selection commitment and cannot authorize a new bid.
func verifyHistoricalAuction(a *protocol.PublicAuction, policy protocol.SignaturePolicy, key protocol.SigningKey) error {
	if err := protocol.VerifySignature(policy, protocol.OpenSigning, &a.Open, a.OpenSignature, key); err != nil {
		return err
	}
	if a.Winner == nil {
		if a.Selection != (protocol.Selection{}) || len(a.SelectionSignature) != 0 || a.Recovery.Notice != nil {
			return errors.New("delayed Selection lacks winner")
		}
	} else {
		auction, err := a.Open.AuctionID()
		if err != nil || a.Selection.AuctionID != auction {
			return errors.Join(err, errors.New("delayed Selection belongs to a different Open"))
		}
		if err := consensus.VerifySelection(a.Open, a.Winner.Bid, a.Selection); err != nil {
			return err
		}
		if err := protocol.VerifySignature(policy, protocol.SelectionSigning, &a.Selection, a.SelectionSignature, key); err != nil {
			return err
		}
	}
	if notice := a.Recovery.Notice; notice != nil {
		expected, err := protocol.NewRecoveryNotice(a.Open, a.Selection, a.Recovery.RecoveryRound, notice.Notice.NoticeTime)
		if err != nil || notice.Notice != expected {
			return errors.New("delayed Notice differs from its Selection context")
		}
		if err := protocol.VerifySignature(policy, protocol.NoticeSigning, &notice.Notice, notice.OriginalHeightValidatorSignature, key); err != nil {
			return err
		}
	} else if a.Recovery.RecoveryRound != 0 {
		return errors.New("missing delayed Notice")
	}
	return nil
}

func auctionAuthorization(a *protocol.PublicAuction) protocol.DeliveryAuthorization {
	return protocol.DeliveryAuthorization{
		Open:     protocol.SignedOpen{Open: a.Open, Signature: a.OpenSignature},
		Selected: protocol.SignedSelection{Selection: a.Selection, Signature: a.SelectionSignature},
		Recovery: a.Recovery,
	}
}

func (n *Node) rememberPublicNotice(a *protocol.PublicAuction) (uint64, error) {
	auth := auctionAuthorization(a)
	return storage.RememberAuthorization(n.cl, a.Open.Height, &auth, n.auction().CheckDeliveryAuthorization)
}

func (n *Node) admitDeliveryWindow(r *protocol.AuctionRecord) error {
	a := r.PublicAuction(nil)
	if r.Recovery.Notice == nil {
		latest, err := storage.LatestAuthorization(n.cl, r.Open.Height)
		if err != nil || latest == nil {
			return err
		}
		if err := n.auction().CheckPreviouslyObservedSelection(latest, &a); err != nil {
			return err
		}
		return consensus.ErrSupersededDelivery
	}
	highest, err := n.rememberPublicNotice(&a)
	if err == nil && r.Recovery.RecoveryRound < highest {
		return consensus.ErrSupersededDelivery
	}
	return err
}
