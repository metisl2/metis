package txmanager

import (
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/metisl2/metis/protocol"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/txpool/blobpool"
	"github.com/ethereum/go-ethereum/core/txpool/legacypool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
)

type SigningRequest struct {
	Domain         Domain
	IntentID       common.Hash
	Nonce, Version uint64
	KeyID          string
	Unsigned       *types.Transaction
	Digest         common.Hash
}

type Publication struct {
	Network         common.Hash
	Target          string
	BatchID         common.Hash
	Offset          uint32
	VersionedHashes []common.Hash
}

func (d Domain) IntentID(n uint64, i Intent, tx *types.Transaction) (common.Hash, error) {
	tag := "METIS_EXECUTOR_TX_INTENT_V1"
	var identity []byte
	var err error
	switch {
	case i.Purpose == CancelPurpose:
		tag = "METIS_CANCEL_TX_INTENT_V1"
		identity, err = rlp.EncodeToBytes(i.Cancels)
	case i.Publication != nil:
		tag = "METIS_DA_TX_INTENT_V1"
		identity, err = rlp.EncodeToBytes(i.Publication)
	default:
		identity, err = rlp.EncodeToBytes(i.Messages)
	}
	if err != nil {
		return common.Hash{}, err
	}
	b, err := rlp.EncodeToBytes(struct {
		Tag             string
		Genesis         common.Hash
		Chain           *big.Int
		Sender          common.Address
		Nonce           uint64
		Purpose         string
		ProtocolVersion protocol.ProtocolVersion
		Authorization   common.Hash
		To              common.Address
		Value           *big.Int
		Identity        rlp.RawValue
	}{tag, d.Genesis, d.ChainID, d.Sender, n, i.Purpose, i.ProtocolVersion, i.Authorization, *tx.To(), tx.Value(), identity})
	if err != nil {
		return common.Hash{}, err
	}
	return crypto.Keccak256Hash(b), nil
}

func checkBlob(tx *types.Transaction, p *Publication) error {
	s := tx.BlobTxSidecar()
	if p == nil || p.Network == (common.Hash{}) || p.Target == "" || p.BatchID == (common.Hash{}) || s == nil || s.Version != types.BlobSidecarVersion1 || tx.BlobGasFeeCap().Sign() <= 0 {
		return errors.New("invalid frozen blob transaction")
	}
	n := len(p.VersionedHashes)
	if n == 0 || n > params.BlobTxMaxBlobs || len(s.Blobs) != n || len(s.Commitments) != n ||
		len(s.Proofs) != n*kzg4844.CellProofsPerBlob || !slices.Equal(tx.BlobHashes(), p.VersionedHashes) ||
		!slices.Equal(s.BlobHashes(), p.VersionedHashes) {
		return errors.New("invalid frozen blob transaction")
	}
	return kzg4844.VerifyCellProofs(s.Blobs, s.Commitments, s.Proofs)
}

type Quote struct{ Tip, Fee, Blob *big.Int }

var ErrFeeCap = errors.New("fee exceeds authorization")

func bump(old *big.Int, pct uint64) *big.Int {
	x := new(big.Int).Mul(old, new(big.Int).SetUint64(pct))
	x.Add(x, big.NewInt(99)).Div(x, big.NewInt(100))
	if x.Sign() == 0 {
		x.SetInt64(1)
	}
	return x.Add(x, old)
}

func validAmount(x *big.Int) bool { return x != nil && x.Sign() >= 0 && x.BitLen() <= 256 }

func MarketQuote(base, tip, blob *big.Int, limits Quote, old *types.Transaction, pct uint64) (Quote, error) {
	if !validAmount(base) || !validAmount(tip) || !validAmount(limits.Tip) || !validAmount(limits.Fee) || (limits.Blob != nil && (!validAmount(blob) || !validAmount(limits.Blob))) || (blob != nil) != (limits.Blob != nil) || (old != nil && (old.Type() == types.BlobTxType) != (blob != nil)) {
		return Quote{}, errors.New("invalid market quote")
	}
	pct = max(pct, legacypool.DefaultConfig.PriceBump)
	if blob != nil {
		pct = max(pct, blobpool.DefaultConfig.PriceBump)
	}
	q := Quote{Tip: new(big.Int).Set(tip)}
	if tip.Cmp(limits.Tip) > 0 {
		q.Tip.Set(limits.Tip)
	}
	if old != nil {
		if x := bump(old.GasTipCap(), pct); x.Cmp(q.Tip) > 0 {
			q.Tip = x
		}
	}
	q.Fee = new(big.Int).Lsh(base, 1)
	q.Fee.Add(q.Fee, q.Tip)
	if old != nil {
		if x := bump(old.GasFeeCap(), pct); x.Cmp(q.Fee) > 0 {
			q.Fee = x
		}
	}
	if blob != nil {
		q.Blob = new(big.Int).Lsh(blob, 1)
		if old != nil {
			if x := bump(old.BlobGasFeeCap(), pct); x.Cmp(q.Blob) > 0 {
				q.Blob = x
			}
		}
		if q.Blob.Cmp(limits.Blob) > 0 {
			return Quote{}, ErrFeeCap
		}
	}
	if q.Tip.Cmp(limits.Tip) > 0 || q.Fee.Cmp(limits.Fee) > 0 {
		return Quote{}, ErrFeeCap
	}
	return q, nil
}

type Result string

const (
	Unknown      Result = "unknown"
	Rejected     Result = "rejected"
	Accepted     Result = "accepted"
	Underpriced  Result = "underpriced"
	LowNonce     Result = "nonce_low"
	HighNonce    Result = "nonce_high"
	Insufficient Result = "insufficient_funds"
)

func classify(err error) Result {
	if err == nil {
		return Accepted
	}
	for _, e := range []struct {
		err  error
		code Result
	}{
		{txpool.ErrAlreadyKnown, Accepted}, {txpool.ErrUnderpriced, Underpriced}, {txpool.ErrReplaceUnderpriced, Underpriced},
		{txpool.ErrTxGasPriceTooLow, Underpriced},
		{core.ErrNonceTooLow, LowNonce}, {core.ErrNonceTooHigh, HighNonce}, {core.ErrInsufficientFunds, Insufficient},
		{core.ErrFeeCapTooLow, Underpriced}, {core.ErrBlobFeeCapTooLow, Underpriced}, {core.ErrIntrinsicGas, Rejected},
	} {
		if errors.Is(err, e.err) || err.Error() == e.err.Error() || strings.HasPrefix(err.Error(), e.err.Error()+":") {
			return e.code
		}
	}
	var response rpc.Error
	if errors.As(err, &response) && response.ErrorCode() == -32602 {
		return Rejected
	}
	return Unknown
}

type Attempt struct {
	At          time.Time
	Result      Result
	OperationID string `json:",omitempty"`
}

type Policy struct {
	PollInterval, BalanceInterval, RPCTimeout                               time.Duration
	StaleAfter, BumpCooldown, Backoff                                       time.Duration
	MaxAutoReplacements, MaxRebroadcasts, MaxSignAttempts, PriceBumpPercent uint64
}

func Defaults(blob bool) Policy {
	if blob {
		return Policy{12 * time.Second, 30 * time.Second, 10 * time.Second, 180 * time.Second, time.Minute, 20 * time.Second, 2, 3, 2, blobpool.DefaultConfig.PriceBump}
	}
	return Policy{5 * time.Second, 30 * time.Second, 10 * time.Second, time.Minute, 30 * time.Second, 10 * time.Second, 3, 3, 2, legacypool.DefaultConfig.PriceBump}
}

type Action string

const (
	ActionInit          Action = "init"
	ActionReport        Action = "report"
	ActionStatus        Action = "status"
	ActionReconcile     Action = "reconcile"
	ActionResumeSigning Action = "resume-signing"
	ActionCancel        Action = CancelPurpose
	ResumeReplacement   Action = "resume_replacement"
	Wait                Action = "wait"
	Replay              Action = "rebroadcast"
	Replace             Action = "replace"
	Resume              Action = "resume"
)

func (a Action) Permitted(replay, replace bool) bool {
	switch a {
	case Replay:
		return replay
	case Replace, ResumeReplacement:
		return replace
	default:
		return true
	}
}

func (r Record) HasBroadcastAttempt() bool {
	return slices.ContainsFunc(r.Versions, func(v Version) bool { return v.Attempts > 0 })
}

// ManualRecoveryRequired reports interrupted manual work, a definitive
// rejection or a stale manual broadcast absent from the pool.
func (r Record) ManualRecoveryRequired(now time.Time, p Policy) bool {
	if r.Included != nil || len(r.Versions) == 0 {
		return false
	}
	last := r.Versions[len(r.Versions)-1]
	if last.OperationID == "" {
		return false
	}
	if len(last.History) == 0 {
		return true
	}
	if slices.ContainsFunc(r.Versions, Version.pending) {
		return false
	}
	attempt := last.History[len(last.History)-1]
	switch attempt.Result {
	case Rejected, Underpriced, LowNonce, HighNonce, Insufficient:
		return true
	case Unknown:
		// A lost response may leave no acceptance timestamp. A later
		// pool sighting establishes acceptance even for this attempt.
		if last.AcceptedAt.IsZero() {
			return now.Sub(attempt.At) >= p.StaleAfter && last.unseenAfterBackoff(now, p)
		}
	}
	return last.stale(now, p) && last.unseenAfterBackoff(now, p)
}

func (r Record) allowsAutomaticRecovery() bool {
	if r.Included != nil || len(r.Versions) == 0 {
		return false
	}
	last := &r.Versions[len(r.Versions)-1]
	return last.Purpose != CancelPurpose && last.OperationID == ""
}

// CanAutoReplace checks version eligibility, permission and remaining attempts
// independently of cooldown.
func (r Record) CanAutoReplace(p Policy, allowed bool) bool {
	return allowed && r.AutoReplacements < p.MaxAutoReplacements && r.allowsAutomaticRecovery()
}

func (r Record) Decide(now time.Time, p Policy, allowReplay, allowReplace, overBase bool) Action {
	if !r.allowsAutomaticRecovery() {
		return Wait
	}
	v := r.Versions[len(r.Versions)-1]
	if now.Before(v.Created) {
		return Wait
	}
	canReplace := r.CanAutoReplace(p, allowReplace)
	if len(v.History) == 0 {
		// An outstanding signing request must keep its digest. Once the
		// signature is durable, a fee rise can block even the first send.
		if len(v.Raw) != 0 && overBase {
			if canReplace && now.Sub(v.Created) >= p.BumpCooldown {
				return Replace
			}
			return Wait
		}
		return v.resumeAction(p, len(r.Versions) == 1, allowReplace)
	}
	last := v.History[len(v.History)-1]
	if now.Before(last.At) || last.Result == Rejected {
		return Wait
	}
	since := v.Created
	if len(r.Versions) == 1 {
		since = v.History[0].At
	}
	stale := v.stale(now, p)
	unseen := v.unseenAfterBackoff(now, p)
	// An evicted transaction can fail preflight indefinitely (e.g. an
	// expired proof). Such failures never consume a broadcast attempt.
	if (stale || overBase || last.Result == Underpriced) && canReplace && now.Sub(since) >= p.BumpCooldown {
		return Replace
	}
	if !allowReplay || overBase || v.Attempts > p.MaxRebroadcasts || now.Before(v.NextReplay) {
		return Wait
	}
	// Both a successful send and a pending pool lookup establish acceptance.
	// A lost response to a later replay does not erase that observation.
	if !v.AcceptedAt.IsZero() {
		if unseen {
			return Replay
		}
		return Wait
	}
	if last.Result == Unknown || last.Result == Insufficient || unseen && (last.Result == LowNonce || last.Result == HighNonce) {
		return Replay
	}
	return Wait
}

// ReplayAfterFeeCap applies to automatic price or budget refusals before
// staging a replacement. Reuse the ordinary replay policy for the old bytes.
func (r Record) ReplayAfterFeeCap(now time.Time, p Policy, allowReplay bool, old *types.Transaction, base, blob *big.Int) bool {
	overBase := base.Cmp(old.GasFeeCap()) > 0 || blob != nil && blob.Cmp(old.BlobGasFeeCap()) > 0
	return r.Decide(now, p, allowReplay, false, overBase) == Replay
}

func (v Version) stale(now time.Time, p Policy) bool {
	return !v.AcceptedAt.IsZero() && now.Sub(v.AcceptedAt) >= p.StaleAfter
}

func (v Version) unseenAfterBackoff(now time.Time, p Policy) bool {
	return !v.UnseenSince.IsZero() && now.Sub(v.UnseenSince) >= p.Backoff
}

func (v Version) pending() bool {
	return !v.LastSeen.IsZero() && v.UnseenSince.IsZero()
}

func (v Version) suppressReplay(operationID string) bool {
	return operationID == "" && v.Attempts > 0 && v.pending()
}

// An exact retry remains bound to the key that may have signed it.
// Replaying stored bytes does not use the configured signer.
func (v Version) checkSigningKey(keyID string) error {
	if len(v.Raw) == 0 && v.KeyID != keyID {
		return errors.New("pending sign request belongs to a different key")
	}
	return nil
}

var ErrSignAttemptsExhausted = errors.New("signature attempt limit reached")

// CheckSignLimit permits reuse of saved bytes even after the last signing attempt.
func (v Version) CheckSignLimit(p Policy) error {
	if len(v.Raw) == 0 && v.SigningAttempts >= p.MaxSignAttempts {
		return ErrSignAttemptsExhausted
	}
	return nil
}

func (v Version) resumeAction(p Policy, initial, allowReplace bool) Action {
	if v.CheckSignLimit(p) != nil {
		return Wait
	}
	if initial {
		return Resume
	}
	if !allowReplace {
		return Wait
	}
	return ResumeReplacement
}
