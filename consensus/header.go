package consensus

import (
	"errors"

	"github.com/metisl2/metis/protocol"
)

// ErrInvalidSignedHeader identifies invalid remote data for public peer scoring.
var ErrInvalidSignedHeader = errors.New("invalid signed header")

// ErrReceiptTime marks an authenticated result outside the live PBTS window.
var ErrReceiptTime = errors.New("result outside PBTS receipt window")

// CheckReceiptTime applies the live PBTS window before first propagation.
func CheckReceiptTime(stamped, received uint64) error {
	const precisionSeconds = 1
	const maxMessageDelaySeconds = 2
	if (received < stamped && stamped-received > precisionSeconds) || (received > stamped && received-stamped > maxMessageDelaySeconds+precisionSeconds) {
		return ErrReceiptTime
	}
	return nil
}

// AuthenticateNextHeader verifies a next-height signature using the installed parent’s role.
// Record import checks the version committed through Open against the schedule.
func (n Round) AuthenticateNextHeader(h protocol.SignedHeader) error {
	if h.Header.Time < h.Header.ExecutionTime || h.Header.NetworkInstanceID != n.Image.NetworkInstanceID() || h.Header.Height == 0 || h.Header.Height != n.Head.H+1 {
		return errors.Join(ErrInvalidSignedHeader, errors.New("header outside current network or height"))
	}
	key, err := n.signingKey(n.Native.ValidatorKey)
	if err != nil {
		return err
	}
	return authenticateResultHeader(h, key, n.Image.Schedule)
}

// A locally unsupported activation prevents authentication. It supplies no
// evidence of a bad signature for peer scoring or conflict detection.
func authenticateResultHeader(h protocol.SignedHeader, key protocol.SigningKey, schedule protocol.Schedule) error {
	v, err := schedule.RequireVersion(h.Header.ExecutionTime)
	if err != nil {
		return err
	}
	if err := protocol.VerifySignature(schedule.Rules(v).Signing, protocol.ResultSigning, &h.Header, h.Signature, key); err != nil {
		return errors.Join(ErrInvalidSignedHeader, err)
	}
	return nil
}

// HeaderConflict authenticates an incoming header against the historical
// validator key and signing policy before comparing results at the same height.
// A conflicting result need not extend the same parent.
func HeaderConflict(prior protocol.ResultHeader, incoming protocol.SignedHeader, key protocol.SigningKey, schedule protocol.Schedule) (bool, error) {
	a, b := &prior, &incoming.Header
	if b.Time < b.ExecutionTime || a.Height != b.Height || a.NetworkInstanceID != b.NetworkInstanceID {
		return false, ErrInvalidSignedHeader
	}
	if err := authenticateResultHeader(incoming, key, schedule); err != nil {
		return false, err
	}
	return *a != *b, nil
}
