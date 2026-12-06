package consensus

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// ErrInvalidSignedHeader identifies invalid remote data for public peer scoring.
var ErrInvalidSignedHeader = errors.New("invalid signed header")

// CheckReceiptTime applies the live PBTS window before first propagation.
func CheckReceiptTime(stamped, received uint64) error {
	const precisionSeconds = 1
	const maxMessageDelaySeconds = 2
	if (received < stamped && stamped-received > precisionSeconds) || (received > stamped && received-stamped > maxMessageDelaySeconds+precisionSeconds) {
		return errors.New("result outside PBTS receipt window")
	}
	return nil
}

// VerifyNextHeader authenticates a live announcement against the installed parent.
// Record import validates the declared profiles before installing the result.
func (n Round) VerifyNextHeader(h protocol.SignedHeader) error {
	if h.Header.Instance != n.Image.ConsensusProfile().Instance || h.Header.Height != n.Head.H+1 || h.Header.ParentID != n.Head.BlockID {
		return errors.Join(ErrInvalidSignedHeader, errors.New("header outside current parent"))
	}
	if err := protocol.VerifySignature(n.SignaturePolicy(), protocol.ResultSigning, &h.Header, h.Signature, n.Native.ValidatorKey); err != nil {
		return errors.Join(ErrInvalidSignedHeader, err)
	}
	return nil
}

// HeaderConflict authenticates a second, distinct header at the same height
// against the validator key and protocol profile selected by installed history.
// The profile claimed inside a conflicting header is part of the signed evidence.
func HeaderConflict(prior, incoming protocol.SignedHeader, key protocol.KeyRecord, profile common.Hash) (bool, error) {
	a, b := &prior.Header, &incoming.Header
	if a.Height != b.Height || a.Instance != b.Instance {
		return false, ErrInvalidSignedHeader
	}
	if err := protocol.VerifySignature(protocol.SignaturePolicyFor(profile), protocol.ResultSigning, b, incoming.Signature, key); err != nil {
		return false, errors.Join(ErrInvalidSignedHeader, err)
	}
	return *a != *b, nil
}
