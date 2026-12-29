package node

import (
	"bytes"
	"context"
	"errors"
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/signing"
	sample "github.com/metisl2/metis/internal/testcandidate"
	"github.com/metisl2/metis/internal/testgenesis"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

type bidRemote struct {
	signing.Key
	calls    int
	fail     error
	after    func()
	response []byte
}

func (*bidRemote) Deterministic() bool { return false }
func (b *bidRemote) SignDigest(ctx context.Context, a signing.Algorithm, d common.Hash) ([]byte, error) {
	b.calls++
	if b.fail != nil {
		return nil, b.fail
	}
	sig, err := b.Key.SignDigest(ctx, a, d)
	b.response = bytes.Clone(sig)
	if b.after != nil {
		b.after()
	}
	return sig, err
}

type expireBeforeReserve struct {
	*testClock
	deadline uint64
}

func (c expireBeforeReserve) Now() uint64 {
	now := c.testClock.Now()
	*c.testClock = testClock(c.deadline + 1)
	return now
}

func TestRaisePoolBidReservation(t *testing.T) {
	for _, id := range []string{"limit", "already-expired", "expires-during-build", "malformed", "execution", "expired", "undispatched", "refused", "unknown", "late", "guard", "cancel", "success"} {
		t.Run(id, func(t *testing.T) {
			n := installed(t, t.TempDir(), testgenesis.Approved(t))
			v := validatorSigner(t, t.TempDir(), 1)
			dir := t.TempDir()
			local := sequencerSigner(t, dir, 2)
			source := fixtureFor(local)
			key := testkeys.Key{Private: source.key}
			sample.Check(t, local.Close())
			remote := &bidRemote{Key: key.Backend()}
			open := func() (*signer.Signer, error) {
				return signer.Open(dir, remote, key.PublicKey(), source, testkeys.Schedule)
			}
			s, err := open()
			sample.Check(t, err)
			defer func() {
				if s != nil {
					sample.Check(t, s.Close())
				}
				sample.Check(t, errors.Join(v.Close(), n.Close()))
			}()
			clock := testClock(n.Head().Time + 1)
			ctx := t.Context()
			o, sig, err := n.auction().SignOpen(ctx, &clock, v, 1)
			sample.Check(t, err)
			prices := consensus.PoolBidPrices{Mode: "fixed", Fixed: consensus.FixedBidPrices{EmptyGwei: 1, FundedGwei: 1}}
			q := workload(t, n)
			var prior protocol.SignedBid
			invalid := id == "malformed" || id == "execution"
			if invalid {
				// A signing backend can retain a correctly signed commitment
				// even when its proposed transaction would fail admission.
				raw := []byte{0xff}
				if id == "execution" {
					raw, err = protocol.MarshalSSZ(&protocol.CandidateInput{Transactions: [][]byte{transferEnvelope(t, n, 3, 99)}})
					sample.Check(t, err)
				}
				packet, e := protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: raw})
				sample.Check(t, e)
				auction, e := o.AuctionID()
				sample.Check(t, e)
				prior.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, raw)
				prior.Bid = protocol.Bid{SequencerKeyID: n.native.Members[0].Key.KeyID, AuctionID: auction, Amount: 1, Payload: protocol.PayloadCommitment(protocol.Hash(auction), prior.Descriptor, nil)}
				plan, e := n.PublicPlan(o.PublicationPlan)
				sample.Check(t, e)
				prior.Signature, e = s.SignBid(ctx, &o, plan, &prior.Bid, packet, &clock)
				sample.Check(t, e)
			} else {
				prior, err = n.BuildPoolBid(ctx, &clock, s, fixedSelection{transactions: q.Transactions}, o, sig, 0, prices)
				sample.Check(t, err)
			}
			_, priorRaw, err := s.Intent(1, protocol.BidSigning, 1, 1)
			sample.Check(t, err)
			remote.calls = 0
			remote.response = nil
			amount := uint64(2)
			child, cancel := context.WithCancel(ctx)
			defer cancel()
			expire := func() { clock = testClock(o.BidDeadline + 1) }
			var bidClock consensus.Clock = &clock
			switch id {
			case "expires-during-build":
				bidClock = expireBeforeReserve{&clock, o.BidDeadline}
			case "already-expired":
				expire()
			case "limit":
				amount = math.MaxUint64
			case "expired", "undispatched":
				s.OnSigningStage = func(p protocol.SigningPurpose, stage string) {
					if p == protocol.BidSigning && stage == "intent" {
						if id == "expired" {
							expire()
						} else {
							cancel()
						}
					}
				}
			case "refused":
				remote.fail = signing.ErrSigningRefused
			case "unknown":
				remote.fail = errors.New("remote disconnected")
			case "late":
				remote.after = expire
			case "guard":
				remote.after = func() { s.SigningGuard = func() error { return errors.New("authorization changed") } }
			case "cancel":
				remote.after = cancel
			}
			raise := func(ctx context.Context) (protocol.SignedBid, error) {
				return n.RaisePoolBid(ctx, bidClock, s, protocol.SignedOpen{Open: o, Signature: sig}, prior, amount, prices)
			}
			result, err := raise(child)
			success := id == "success"
			if success != (err == nil) || success != (len(result.Signature) > 0) {
				t.Fatal("response", err)
			}
			if (id == "undispatched" || id == "cancel") && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if id == "already-expired" && err.Error() != "bid build deadline passed" {
				t.Fatal("pre-execution deadline", err)
			}
			if id == "expires-during-build" && err.Error() != protocol.BidSigning.String()+" signing deadline passed" {
				t.Fatal("pre-reservation deadline", err)
			}
			if id == "malformed" && err.Error() != "invalid reserved candidate" {
				t.Fatal(err)
			}
			if id == "execution" {
				if failure, ok := errors.AsType[*execution.TransactionError](err); !ok || failure.Index != 0 {
					t.Fatal(err)
				}
			}
			preReservation := id == "limit" || id == "already-expired" || id == "expires-during-build" || invalid
			dispatched := !preReservation && id != "expired" && id != "undispatched"
			if remote.calls != 0 && !dispatched || remote.calls != 1 && dispatched {
				t.Fatal("backend calls", remote.calls)
			}
			pending := id == "unknown" || id == "late" || id == "guard"
			if pending != errors.Is(err, signer.ErrSigningResponseUnknown) {
				t.Fatal(err)
			}
			h, wire, err := s.Intent(1, protocol.BidSigning, 1, amount)
			sample.Check(t, err)
			if preReservation {
				if len(h)+len(wire) != 0 {
					t.Fatal("reserved after rejection")
				}
			} else {
				var b protocol.Bid
				sample.Check(t, protocol.UnmarshalSSZ(&b, h))
				q.BidGwei = amount
				ref, e := n.round().PreExecuteNormal(ctx, &o, 0, &q)
				sample.Check(t, e)
				if b.Amount != amount || b.ExecutionHash != ref.Execution.Block.Hash() || ref.Execution.Rewards.BidGwei != amount || !bytes.Equal(priorRaw, wire) {
					t.Fatal("changed candidate or stale payment")
				}
			}
			sample.Check(t, s.Close())
			s = nil
			db, err := storage.OpenSignerJournal(dir)
			sample.Check(t, err)
			p, err := storage.PendingRemoteSigning(db)
			sample.Check(t, err)
			if p != pending {
				t.Fatal("pending", p)
			}
			if p {
				record, e := db.Get([]byte("pending-remote-signing"))
				sample.Check(t, e)
				if id != "unknown" && (len(remote.response) == 0 || !bytes.HasSuffix(record, remote.response)) {
					t.Fatal("withheld response not retained")
				}
			}
			oldSlot := storage.NewSigningSlot(protocol.BidSigning, 1, 1, 1)
			oldSignature, err := oldSlot.ReadSignature(db)
			sample.Check(t, err)
			_, oldWire, err := oldSlot.ReadIntent(db)
			sample.Check(t, err)
			if oldSignature == nil || !bytes.Equal(*oldSignature, prior.Signature) || !bytes.Equal(oldWire, priorRaw) {
				t.Fatal("changed previous obligation")
			}
			slot := storage.NewSigningSlot(protocol.BidSigning, 1, 1, amount)
			stored, err := slot.ReadSignature(db)
			sample.Check(t, err)
			header, material, err := slot.ReadIntent(db)
			sample.Check(t, err)
			if !bytes.Equal(header, h) || !bytes.Equal(material, wire) {
				t.Fatal("journal changed on reopen")
			}
			signed := id == "success" || id == "cancel"
			if signed != (stored != nil) || signed && !bytes.Equal(*stored, remote.response) {
				t.Fatal("wrong durable response")
			}
			sample.Check(t, db.Close())
			s, err = open()
			if pending {
				if !errors.Is(err, signer.ErrSigningResponseUnknown) || s != nil {
					t.Fatal("unresolved signer reopened", err)
				}
				return
			}
			sample.Check(t, err)
			remote.after, remote.fail = nil, nil
			remote.calls = 0
			if invalid {
				return
			}
			if !preReservation {
				if _, err = raise(ctx); err == nil {
					t.Fatal("superseded bid accepted")
				}
			}
			got, err := n.BuildPoolBid(ctx, &clock, s, nil, o, sig, 0, prices)
			if id == "expired" {
				if err == nil || len(got.Signature) > 0 || remote.calls != 0 {
					t.Fatal("late dispatch or fallback", err)
				}
				return
			}
			sample.Check(t, err)
			if preReservation {
				if !bytes.Equal(got.Signature, prior.Signature) || remote.calls != 0 {
					t.Fatal("changed old response")
				}
			} else if got.Bid.Amount != 2 || got.Descriptor != prior.Descriptor || signed && (remote.calls != 0 || !bytes.Equal(got.Signature, *stored)) || !signed && remote.calls != 1 {
				t.Fatal("wrong retry", got.Bid.Amount, remote.calls)
			}
		})
	}
}
