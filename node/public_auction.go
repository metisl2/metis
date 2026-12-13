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

// ObserveInstalledNotice authenticates delayed live authorization at its
// historical parent before comparing it with the installed Result.
func (n *Node) ObserveInstalledNotice(a *protocol.PublicAuction) error {
	return n.observeInstalledNotice(a, nil)
}

// ObserveInstalledNoticeFrom also verifies a direct sender's historical route.
func (n *Node) ObserveInstalledNoticeFrom(a *protocol.PublicAuction, route protocol.SignedRoute, peer []byte, now uint64) error {
	return n.observeInstalledNotice(a, func(authority consensus.RouteAuthority) error {
		return authority.VerifyValidator(route, peer, now)
	})
}

func (n *Node) observeInstalledNotice(a *protocol.PublicAuction, verifyRoute func(consensus.RouteAuthority) error) error {
	if n.halted {
		return consensus.ErrSafetyHalt
	}
	if a.Recovery.Notice == nil {
		return nil
	}
	r, err := n.Records().InstalledReplay(a.Open.Height)
	if err != nil {
		return err
	}
	if a.Open.Parent != r.Open.Parent || a.Winner == nil {
		return errors.New("delayed Notice lacks its Selection or installed parent")
	}
	// Replay authenticated this key at the parent. The supported profiles all
	// use ML-DSA-65, including when state pruning removed that parent's roles.
	policy := protocol.SignaturePolicyFor(r.Open.ProtocolProfile)
	ref := protocol.KeyRecord{Algorithm: protocol.MLDSA65Algorithm, KeyID: r.Open.ValidatorKeyID}
	if verifyRoute != nil {
		if err := verifyRoute(consensus.RouteAuthority{
			Instance: r.Open.Instance, SignaturePolicy: policy, PublicKey: n.PublicKey,
			Operators: map[uint64]protocol.KeyRecord{0: ref},
		}); err != nil {
			return err
		}
	}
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
	auction, err := a.Open.AuctionID()
	if err != nil {
		return err
	}
	if a.Selection.AuctionID != auction {
		return errors.New("delayed Selection belongs to a different Open")
	}
	if err := consensus.VerifySelection(a.Open, a.Winner.Bid, a.Selection); err != nil {
		return err
	}
	key, err := ref.Resolve(protocol.NetworkInstanceID(r.Open.Instance), n.PublicKey)
	if err != nil {
		return err
	}
	if err := protocol.VerifySignature(policy, protocol.OpenSigning, &a.Open, a.OpenSignature, key); err != nil {
		return err
	}
	if err := protocol.VerifySignature(policy, protocol.SelectionSigning, &a.Selection, a.SelectionSignature, key); err != nil {
		return err
	}
	notice := a.Recovery.Notice
	expected, err := protocol.NewRecoveryNotice(a.Open, a.Selection, a.Recovery.RecoveryRound, notice.Notice.NoticeTime)
	if err != nil || notice.Notice != expected {
		return errors.New("delayed Notice differs from its Selection context")
	}
	if err := protocol.VerifySignature(policy, protocol.NoticeSigning, &notice.Notice, notice.OriginalHeightValidatorSignature, key); err != nil {
		return err
	}
	if r.Open == a.Open && r.Selection == a.Selection &&
		protocol.CompatibleDecisionWindow(r.Open, notice.Notice.WindowStart, r.Body.DecisionWindowStart) {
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
	}{publicNoticeAuthorization(a), result})
	if err != nil {
		return err
	}
	return n.haltOnConflict(evidence)
}

func publicNoticeAuthorization(a *protocol.PublicAuction) protocol.DeliveryAuthorization {
	return protocol.DeliveryAuthorization{
		Open:     protocol.SignedOpen{Open: a.Open, Signature: a.OpenSignature},
		Selected: protocol.SignedSelection{Selection: a.Selection, Signature: a.SelectionSignature},
		Recovery: a.Recovery,
	}
}

func (n *Node) rememberPublicNotice(a *protocol.PublicAuction) (uint64, error) {
	auth := publicNoticeAuthorization(a)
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
