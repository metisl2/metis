package signer

import (
	"bytes"
	"crypto/mldsa"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func TestProofRangePreservesSignerResponsibilities(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	s := &Signer{db: db}
	installed := 0
	install := func() error { installed++; return nil }
	if err := s.InstallIdleRange(1, 3, install); err != nil || installed != 1 {
		t.Fatal("idle signer blocked", err)
	}
	slot := storage.NewSigningSlot(protocol.BidSigning, 2, protocol.FirstAttempt, 12)
	if _, err := slot.Reserve(db, common.Hash{}, common.Hash{1}, []byte{3}, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.InstallIdleRange(1, 3, install); err == nil || installed != 1 {
		t.Fatal("proof consumed height with a signed obligation")
	}
	body, _, err := slot.ReadIntent(db)
	if err != nil || !bytes.Equal(body, []byte{3}) {
		t.Fatal("intent changed", err)
	}
}

type retirementFaultDB struct {
	ethdb.KeyValueStore
	phase string
}

func (d *retirementFaultDB) NewBatch() ethdb.Batch {
	return &retirementFaultBatch{d.KeyValueStore.NewBatch(), d}
}

func (d *retirementFaultDB) SyncKeyValue() error {
	if d.phase == "sync" {
		return errRetirementFault
	}
	if err := d.KeyValueStore.SyncKeyValue(); err != nil {
		return err
	}
	if d.phase == "after sync" {
		return errRetirementFault
	}
	return nil
}

type retirementFaultBatch struct {
	ethdb.Batch
	db *retirementFaultDB
}

var errRetirementFault = errors.New("injected retirement failure")

func (b *retirementFaultBatch) Write() error {
	if b.db.phase == "before commit" {
		return errRetirementFault
	}
	if err := b.Batch.Write(); err != nil {
		return err
	}
	if b.db.phase == "after commit" {
		return errRetirementFault
	}
	return nil
}

func TestRetirementCommitBoundaries(t *testing.T) {
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	signed, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	r, err := signed.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	backend, err := signing.NewLocalKey(key)
	if err != nil {
		t.Fatal(err)
	}
	public, err := NativeSigningKey(backend)
	if err != nil {
		t.Fatal(err)
	}
	network := protocol.NetworkInstanceID(signed.Open.NetworkInstanceID)
	a := SigningRetirement{NetworkInstanceID: signed.Open.NetworkInstanceID, KeyID: common.Hash(public.ID(network)), Through: r.Public().Header().Height, LastBlockID: common.Hash{1}, AcceptedID: common.Hash{2}}
	load := func(uint64) (protocol.NativeReplay, error) { return r, nil }
	verify := func(anchor SigningRetirement) error {
		if anchor != a {
			return errors.New("wrong retirement anchor")
		}
		return nil
	}
	const childDir = "METIS_SIGNER_RETIREMENT_CRASH_DIR"
	const crashStatus = 73
	for _, phase := range []string{"before commit", "after commit", "sync", "after sync"} {
		if childPhase := os.Getenv("METIS_SIGNER_RETIREMENT_PHASE"); childPhase != "" && childPhase != phase {
			continue
		}
		t.Run(phase, func(t *testing.T) {
			dir := os.Getenv(childDir)
			child := dir != ""
			if !child {
				dir = t.TempDir()
			}
			open := func() *Signer {
				schedule, _ := protocol.NewSchedule(1, 0, nil)
				s, err := Open(dir, backend, public, l1source.ArchivedFacts{}, schedule)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			stale := signed.Winner
			stale.Bid.AuctionID = common.Hash{7}
			next := signed.Open
			next.Height++
			next.Parent.BlockID = a.LastBlockID
			if child {
				s := open()
				if _, err := s.SignOpen(t.Context(), &signed.Open, nil); err != nil {
					t.Fatal(err)
				}
				// Both validator intake paths journal packets before freezeBids filters them.
				if err := s.RecordBid(signed.Open, 0, signed.Open.BidDeadline, stale, ""); err != nil {
					t.Fatal(err)
				}
				s.db = &retirementFaultDB{s.db, phase}
				if err := s.ReconcileBatch(1, a, load, verify, func() error { return nil }); !errors.Is(err, errRetirementFault) {
					t.Fatalf("retirement did not reach injected %s failure: %v", phase, err)
				}
				if _, err := s.SignOpen(t.Context(), &next, nil); !errors.Is(err, errRetirementFault) {
					t.Fatalf("uncertain durable fence allowed signing: %v", err)
				}
				os.Exit(crashStatus)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRetirementCommitBoundaries$")
			cmd.Env = append(os.Environ(), childDir+"="+dir, "METIS_SIGNER_RETIREMENT_PHASE="+phase)
			out, err := cmd.CombinedOutput()
			var crashed *exec.ExitError
			if !errors.As(err, &crashed) || crashed.ExitCode() != crashStatus {
				t.Fatalf("child failed: %v: %s", err, out)
			}
			s := open()
			defer func() { _ = s.Close() }()
			rows, err := storage.BidReceipts(s.db, signed.Open.Height, signed.Open.Attempt)
			if err != nil {
				t.Fatal(err)
			}
			intent, _, err := s.Intent(a.Through, protocol.OpenSigning, signed.Open.Attempt)
			if err != nil {
				t.Fatal(err)
			}
			if phase == "before commit" && s.RetiredThrough() != 0 || phase == "after sync" && s.RetiredThrough() != a.Through {
				t.Fatal("journal at wrong boundary", s.RetiredThrough())
			}
			if s.RetiredThrough() == 0 {
				if intent == nil || len(rows) != 1 || rows[0].Bid.Bid != stale.Bid {
					t.Fatal("failed batch lost active duties")
				}
				if err := s.ReconcileBatch(1, a, load, verify, func() error { return nil }); err != nil {
					t.Fatal("retirement retry", err)
				}
			} else if s.RetiredThrough() != a.Through || intent != nil || len(rows) != 0 {
				t.Fatal("visible batch was partially applied")
			}
			if _, err := s.SignOpen(t.Context(), &next, nil); err == nil {
				t.Fatal("retirement alone cleared the startup fence")
			}
			if err := s.CheckHistory(protocol.Head{H: a.Through, BlockID: a.LastBlockID}, nil, load, verify); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SignOpen(t.Context(), &signed.Open, nil); err == nil {
				t.Fatal("retired height escaped durable fence")
			}
			if _, err := s.SignOpen(t.Context(), &next, nil); err != nil {
				t.Fatal("fresh signing after recovery", err)
			}
		})
	}
}

func deliveryReplay(t *testing.T, auction protocol.AuctionBuild, header protocol.ResultHeader, original []byte) protocol.NativeReplay {
	t.Helper()
	auction.Open.Height = 1
	auction.Open.MaxCandidateBytes = protocol.MaxCandidateBytes
	header.Height = 1
	r := protocol.Record{Open: auction.Open, Header: header, OriginalInput: original, Selection: auction.Selection, Decision: auction.Decision}
	desc := auction.Winner.Descriptor
	if desc.OriginalByteLength == 0 {
		desc = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, []byte{1})
	}
	id, err := r.Open.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	r.Winner.Descriptor = desc
	r.Winner.Bid.AuctionID = id
	r.Winner.Bid.Payload = protocol.PayloadCommitment(protocol.Hash(id), desc, nil)
	r.Header.BodyRoot, err = r.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestReplayDeliveryJudgmentWindow(t *testing.T) {
	schedule, err := protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	candidate := protocol.CandidateDelivery{OriginalInput: []byte{8, 0, 0, 0, 8, 0, 0, 0}}
	raw, err := protocol.MarshalSSZ(&candidate)
	if err != nil {
		t.Fatal(err)
	}
	notice := protocol.RecoveryNotice{RecoveryRound: 1, WindowStart: 20, RevealDeadline: 30}
	for _, tc := range []struct {
		name             string
		at               uint64
		delivered, valid bool
	}{
		{"before authorized recovery window", 19, true, false},
		{"available at deadline", 30, true, true},
		{"available after deadline", 31, true, false},
		{"absence before deadline", 29, false, false},
		{"absence at deadline", 30, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			defer func() { _ = db.Close() }()
			s := &Signer{db: db, schedule: schedule}
			var header protocol.ResultHeader
			var original []byte
			var auction protocol.AuctionBuild
			auction.Open.MaxCandidateBytes = protocol.MaxCandidateBytes
			auction.Open.ProtocolVersion = protocol.ProtocolV1
			auction.Open.Height = 1
			header.Time = 40
			auction.Open.RevealWindow = 10
			auction.Selection.RevealDeadline = 10
			auction.Decision.DecisionWindowStart = notice.WindowStart
			header.Kind = uint8(protocol.NoReveal)
			auth := protocol.DeliveryAuthorization{Open: protocol.SignedOpen{Open: auction.Open}, Selected: protocol.SignedSelection{Selection: auction.Selection},
				Recovery: protocol.DeliveryRecovery{RecoveryRound: 1, Notice: &protocol.SignedRecoveryNotice{Notice: notice}}}
			if err := storage.StoreAuthorization(db, 1, &auth); err != nil {
				t.Fatal(err)
			}
			var receipt []byte
			if tc.delivered {
				header.Kind = uint8(protocol.Normal)
				original = candidate.OriginalInput
				auction.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, original)
				receipt = raw
			}
			if err := storage.StoreReceivedDelivery(db, 1, 1, tc.at, receipt); err != nil {
				t.Fatal(err)
			}
			r := deliveryReplay(t, auction, header, original)
			if err := s.checkDelivery(&r, nil); (err == nil) != tc.valid {
				t.Fatalf("delivery at %d: %v", tc.at, err)
			}
		})
	}
}

func TestReceiptAndBudgetCommitTogether(t *testing.T) {
	for _, phase := range []string{"before commit", "after commit", "sync", "after sync"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			o := protocol.Open{Height: 1, Attempt: 1, OpenTime: 2, BidDeadline: 4}
			id := reserveJournal(t, db, o)
			s := &Signer{db: &retirementFaultDB{KeyValueStore: db, phase: phase}}
			packet := protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, SequencerIndex: 0, Amount: 10}}
			if err := s.RecordBid(o, 0, 4, packet, "first"); !errors.Is(err, errRetirementFault) {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			s = &Signer{db: db}
			want := 1
			if phase == "before commit" {
				want = 0
			}
			rows, err := s.BidReceipts(o)
			if err != nil || len(rows) != want {
				t.Fatal("partial receipt", len(rows), err)
			}
			count, err := storage.ProposalCount(db, 1, 1, 0)
			if err != nil || count != uint64(want) {
				t.Fatal("partial reservation", count, err)
			}
		})
	}
}
func reserveJournal(t *testing.T, db ethdb.KeyValueStore, o protocol.Open) common.Hash {
	t.Helper()
	raw, err := protocol.MarshalSSZ(&o)
	if err != nil {
		t.Fatal(err)
	}
	slot := storage.NewSigningSlot(protocol.OpenSigning, o.Height, o.Attempt)
	if _, err := slot.Reserve(db, o.Parent.BlockID, common.Hash{}, raw, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	id, err := o.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestBidJournalCompleteness(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"intact", ""}, {"tail", "total mismatch"}, {"only row", "total mismatch"}, {"tail and budget", "total mismatch"},
		{"gap", "noncontiguous"}, {"no budget", "missing bid proposal budget"}, {"count", "budget mismatch"},
		{"orphan budget", "budget mismatch"}, {"bad key", "counter encoding"}, {"duplicate", "duplicate bid receipt"},
		{"wrong auction", "receipt auction mismatch"}, {"late", "outside attempt"}, {"missing metadata", "missing bid journal metadata"},
		{"unknown version", "unsupported bid journal version"}, {"wrong metadata", "journal auction mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			o := protocol.Open{Height: 1, Attempt: 1, OpenTime: 2, BidDeadline: 4}
			id := reserveJournal(t, db, o)
			s := &Signer{db: db}
			first := protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, Amount: 10}}
			last := protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, SequencerIndex: 64, Amount: 12}}
			if tc.name == "intact" {
				if rows, err := s.BidReceipts(o); err != nil || len(rows) != 0 {
					t.Fatal("empty journal", err)
				}
				if err := s.RecordBid(o, 1, 2, first, "a"); err == nil {
					t.Fatal("skipped initial receipt")
				}
			}
			if err := s.RecordBid(o, 0, 2, first, "a"); err != nil {
				t.Fatal(err)
			}
			if tc.name == "intact" {
				if err := s.RecordBid(o, 0, 3, last, "b"); err == nil {
					t.Fatal("overwrote receipt")
				}
			}
			if tc.name != "only row" {
				if err := s.RecordBid(o, 1, 4, last, "b"); err != nil {
					t.Fatal(err)
				}
			}
			reserveJournal(t, db, o)
			key := func(prefix string, parts ...uint64) []byte {
				k := binary.BigEndian.AppendUint64([]byte(prefix), o.Height)
				k = binary.BigEndian.AppendUint64(k, o.Attempt)
				for _, part := range parts {
					k = binary.BigEndian.AppendUint64(k, part)
				}
				return k
			}
			row0, row1, budget, meta := key("bids/", 0), key("bids/", 1), key("bid-work/", 64), key("bid-journal/")
			switch tc.name {
			case "only row", "gap":
				err = db.Delete(row0)
			case "tail":
				err = db.Delete(row1)
			case "tail and budget":
				err = errors.Join(db.Delete(row1), db.Delete(budget))
			case "no budget":
				err = db.Delete(budget)
			case "count":
				err = db.Put(budget, binary.BigEndian.AppendUint64(nil, 2))
			case "orphan budget":
				err = db.Put(key("bid-work/", 99), binary.BigEndian.AppendUint64(nil, 1))
			case "bad key":
				err = db.Put(key("bid-work/"), binary.BigEndian.AppendUint64(nil, 1))
			case "duplicate", "wrong auction", "late":
				row := storage.BidReceipt{At: 4, Bid: last}
				switch tc.name {
				case "duplicate":
					row.Bid = first
				case "wrong auction":
					row.Bid.Bid.AuctionID[0] ^= 1
				case "late":
					row.At++
				}
				raw, e := protocol.MarshalSSZ(&row)
				if e != nil {
					t.Fatal(e)
				}
				err = db.Put(row1, raw)
			case "missing metadata":
				err = db.Delete(meta)
			case "unknown version", "wrong metadata":
				j, e := storage.ReadBidJournal(db, o)
				if e != nil {
					t.Fatal(e)
				}
				if tc.name == "unknown version" {
					j.Version++
				} else {
					j.AuctionID[0] ^= 1
				}
				raw, e := protocol.MarshalSSZ(&j)
				if e != nil {
					t.Fatal(e)
				}
				err = db.Put(meta, raw)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = storage.OpenSignerJournal(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			s = &Signer{db: db}
			rows, err := s.BidReceipts(o)
			if tc.reason != "" {
				if err == nil || !strings.Contains(err.Error(), tc.reason) || rows != nil {
					t.Fatal("expected", tc.reason, "got", len(rows), err)
				}
				return
			}
			if err != nil || len(rows) != 2 || rows[0].Bid != first.Bid || rows[1].Bid != last.Bid {
				t.Fatal("restored order", err)
			}
			if peer, err := s.BidProvider(o, last); err != nil || peer != "b" {
				t.Fatal("provider", peer, err)
			}
		})
	}
}

func TestBidIntakeFailedBatches(t *testing.T) {
	dir := t.TempDir()
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	backend, err := signing.NewLocalKey(key)
	if err != nil {
		t.Fatal(err)
	}
	public, err := NativeSigningKey(backend)
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	open := func() *Signer {
		s, err := Open(dir, backend, public, l1source.ArchivedFacts{}, schedule)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	o := protocol.Open{NetworkInstanceID: common.Hash{1}, ProtocolVersion: protocol.ProtocolV1,
		Height: 1, Attempt: 1, ExecutionTime: 2, OpenTime: 2, BidDeadline: 4}
	o.ValidatorKeyID = public.ID(protocol.NetworkInstanceID(o.NetworkInstanceID))
	if _, err := s.SignOpen(t.Context(), &o, nil); err != nil {
		t.Fatal(err)
	}
	id, err := o.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	faults := &retirementFaultDB{KeyValueStore: s.db}
	s.db = faults
	if err := s.SetBidIntakePending(o, true); err != nil {
		t.Fatal(err)
	}
	bid := protocol.SignedBid{Bid: protocol.Bid{AuctionID: id, Amount: 10}}
	if err := s.RecordBid(o, 0, 3, bid, "first"); err != nil {
		t.Fatal(err)
	}
	faults.phase = "before commit"
	bid.Bid.Amount = 12
	if err := s.RecordBid(o, 1, 4, bid, "raise"); !errors.Is(err, errRetirementFault) {
		t.Fatal("raise did not reach batch write", err)
	}
	if err := s.CloseAttempt(1, 1); !errors.Is(err, errRetirementFault) {
		t.Fatal("closure did not reach batch write", err)
	}
	faults.phase = ""
	if err := s.SetBidIntakePending(o, true); err == nil {
		t.Fatal("reopened interrupted intake")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer func() { _ = s.Close() }()
	j, err := storage.ReadBidJournal(s.db, o)
	if err != nil || j.Intake != storage.IntakePending || j.Total != 1 {
		t.Fatal("lost pending state", j, err)
	}
	if err := s.SetBidIntakePending(o, true); err == nil {
		t.Fatal("reopened interrupted intake after restart")
	}
	if err := s.CloseAttempt(1, 1); !errors.Is(err, ErrAttemptClosed) {
		t.Fatal(err)
	}
}

type noticeReadFault struct {
	ethdb.KeyValueStore
	err error
}

func (d noticeReadFault) Get(key []byte) ([]byte, error) {
	if len(key) != 0 && key[0] == byte(protocol.NoticeSigning) && key[len(key)-1] == 1 {
		return nil, d.err
	}
	return d.KeyValueStore.Get(key)
}

func TestSealedNoticeReadRetry(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	raw, err := os.ReadFile("../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	record, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	notice := &protocol.SignedRecoveryNotice{Notice: protocol.RecoveryNotice{
		H: 1, RecoveryRound: 1,
	}}
	digest, err := protocol.SigningDigest(protocol.NoticeSigning, &notice.Notice)
	if err != nil {
		t.Fatal(err)
	}
	notice.OriginalHeightValidatorSignature, err = key.SignDeterministic(digest[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	recovery := protocol.DeliveryRecovery{RecoveryRound: 1, Notice: notice}
	slot := storage.NewSigningSlot(protocol.NoticeSigning, 1, 1)
	body, err := protocol.MarshalSSZ(&notice.Notice)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slot.Reserve(db, common.Hash{}, common.Hash{}, body, nil, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := slot.StoreSignature(db, notice.OriginalHeightValidatorSignature); err != nil {
		t.Fatal(err)
	}
	outage := errors.New("interrupted Notice read")
	schedule, err := protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &Signer{db: noticeReadFault{db, outage}, schedule: schedule, publicKey: protocol.SigningKey{Algorithm: protocol.MLDSA65Algorithm, PublicKey: key.PublicKey().Bytes()}}
	if err := s.checkSealedNotice(1, record.Open.ProtocolVersion, recovery); !errors.Is(err, outage) || errors.Is(err, storage.ErrConflictingSigningIntent) {
		t.Fatal("wrong read failure classification", err)
	}
	s.db = db
	if err := s.checkSealedNotice(1, record.Open.ProtocolVersion, recovery); err != nil {
		t.Fatal("failed to retry Notice", err)
	}
	notice.OriginalHeightValidatorSignature[0] ^= 1
	if err := s.checkSealedNotice(1, record.Open.ProtocolVersion, recovery); !errors.Is(err, storage.ErrConflictingSigningIntent) {
		t.Fatal("accepted changed Notice signature", err)
	}
	if err := slot.StoreSignature(db, notice.OriginalHeightValidatorSignature); err != nil {
		t.Fatal(err)
	}
	if err := s.checkSealedNotice(1, record.Open.ProtocolVersion, recovery); !errors.Is(err, storage.ErrConflictingSigningIntent) || !errors.Is(err, protocol.ErrInvalidSignatureValues) {
		t.Fatal("accepted matching but invalid Notice signatures", err)
	}
}

func TestDeliveredWitnessBounds(t *testing.T) {
	refs := []protocol.KeyRevealCommitment{{Sequence: 1}, {Sequence: 2}}
	input, err := protocol.MarshalSSZ(&protocol.CandidateInput{KeyReveals: refs})
	if err != nil {
		t.Fatal(err)
	}
	witnesses := []protocol.KeyRevealSidecar{{Reveal: refs[0]}, {Reveal: refs[1]}, {Reveal: refs[1]}}
	for _, tc := range []struct {
		name      string
		predicate uint8
		count     int
		valid     bool
	}{
		{"first fault retains prefix", protocol.InvalidKeyRevealPredicate, 2, true},
		{"more than committed reveals", protocol.InvalidKeyRevealPredicate, 3, false},
		{"execution fault cannot truncate", protocol.InvalidExecutionHashPredicate, 3, false},
		{"block size fault cannot truncate", protocol.InvalidExecutionBlockSizePredicate, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var header protocol.ResultHeader
			var original []byte
			var auction protocol.AuctionBuild
			header.Kind = uint8(protocol.InvalidPayload)
			auction.Decision.Predicate = tc.predicate
			original = input
			auction.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, input)
			if tc.predicate == protocol.InvalidKeyRevealPredicate {
				auction.Decision.Evidence = protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector, Data: protocol.KeyRevealFaultLocator{Stage: protocol.KeyRevealFaultSequence}}
			}
			r := deliveryReplay(t, auction, header, original)
			retained := witnesses[:2]
			if tc.predicate == protocol.InvalidKeyRevealPredicate {
				retained = witnesses[:1]
			}
			local := &sealedResult{Record: protocol.SnapshotSignedRecord(&protocol.Record{KeyRevealWitnesses: retained})}
			raw, err := protocol.MarshalSSZ(&protocol.CandidateDelivery{OriginalInput: input, KeyRevealWitnesses: witnesses[:tc.count]})
			if err != nil {
				t.Fatal(err)
			}
			err = checkDeliveredCandidate(&r, raw, local)
			if tc.valid && err != nil || !tc.valid && !errors.Is(err, storage.ErrConflictingSigningIntent) {
				t.Fatal("wrong witness bounds", err)
			}
		})
	}
}
