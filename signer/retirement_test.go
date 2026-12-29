package signer_test

import (
	"errors"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/storage"
)

func TestSigningRetirementRestart(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	operator := testkeys.Key{Private: key}
	backend := operator.Backend()
	dir := t.TempDir()
	open := func() *signer.Signer {
		s, err := signer.Open(dir, backend, operator.PublicKey(), l1source.ArchivedFacts{}, testkeys.Schedule)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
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
	h := r.Public().Header().Height
	if h != 1 {
		t.Fatal("fixture must start at genesis")
	}
	network := protocol.NetworkInstanceID(signed.Open.NetworkInstanceID)
	a := signer.SigningRetirement{NetworkInstanceID: signed.Open.NetworkInstanceID, KeyID: common.Hash(operator.PublicKey().ID(network)), Through: h, LastBlockID: common.Hash{3}, AcceptedID: common.Hash{4}}
	load := func(uint64) (protocol.NativeReplay, error) { return r, nil }
	verify := func(v signer.SigningRetirement) error {
		if v != a {
			return errors.New("wrong accepted history")
		}
		return nil
	}
	if _, err = s.SignOpen(t.Context(), &signed.Open, nil); err != nil {
		t.Fatal(err)
	}
	next := signed.Open
	next.Height++
	next.Parent.BlockID = a.LastBlockID
	if _, err = s.SignOpen(t.Context(), &next, nil); err != nil {
		t.Fatal(err)
	}
	losing := signed.Winner.Bid
	losing.SequencerKeyID = operator.PublicKey().ID(network)
	losing.Amount++
	if _, err = s.SignBid(t.Context(), &signed.Open, nil, &losing, nil, clock(signed.Open.BidDeadline)); err != nil {
		t.Fatal(err)
	}
	edited := *signed
	edited.Open.OpenTime++
	id, err := edited.Open.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	edited.Winner.Bid.AuctionID = id
	edited.Winner.Bid.Payload = protocol.PayloadCommitment(protocol.Hash(id), edited.Winner.Descriptor, nil)
	edited.Header.BodyRoot, err = edited.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	conflict, err := edited.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileBatch(1, a, func(uint64) (protocol.NativeReplay, error) { return conflict, nil }, verify, func() error { return nil }); err == nil {
		t.Fatal("conflict retired")
	}
	if body, _, err := s.Intent(h, protocol.OpenSigning, signed.Open.Attempt); err != nil || body == nil {
		t.Fatal("failed retirement erased intent", err)
	}
	withdrawn := errors.New("historical approval changed")
	if err := s.ReconcileBatch(1, a, load, verify, func() error { return withdrawn }); !errors.Is(err, withdrawn) || s.RetiredThrough() != 0 {
		t.Fatal("unauthorized journal commit", err)
	}
	if body, _, err := s.Intent(h, protocol.OpenSigning, signed.Open.Attempt); err != nil || body == nil {
		t.Fatal("rejected commit erased intent", err)
	}
	// Race a new bid revision against finality reconciliation while the
	// retirement transaction owns the journal. It must never reach dispatch.
	racing := losing
	racing.Amount++
	started, finished := make(chan struct{}), make(chan error, 1)
	dispatchDuringRetirement := func(v signer.SigningRetirement) error {
		go func() {
			close(started)
			_, err := s.SignBid(t.Context(), &signed.Open, nil, &racing, nil, clock(signed.Open.BidDeadline))
			finished <- err
		}()
		<-started
		return verify(v)
	}
	if err := s.CompactJournal(); err != nil {
		t.Fatal(err)
	}
	before, err := storage.DatabaseFileBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileBatch(1, a, load, dispatchDuringRetirement, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err == nil || err.Error() != "height fenced by signer retirement" {
		t.Fatal("bid racing the retirement dispatched", err)
	}
	if err := s.CompactJournal(); err != nil {
		t.Fatal(err)
	}
	after, err := storage.DatabaseFileBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("H1 signer journal files before=%d B after=%d B", before, after)
	if body, _, err := s.Intent(h, protocol.BidSigning, signed.Open.Attempt, racing.Amount); err != nil || body != nil {
		t.Fatal("retired height acquired a racing signing duty", err)
	}
	if body, _, err := s.Intent(h, protocol.OpenSigning, signed.Open.Attempt); err != nil || body != nil {
		t.Fatal("retired intent remains", err)
	}
	if body, _, err := s.Intent(h, protocol.BidSigning, signed.Open.Attempt, losing.Amount); err != nil || body != nil {
		t.Fatal("closed unselected bid remains", err)
	}
	if err := s.CheckBidOpen(&signed.Open, nil); !errors.Is(err, storage.ErrConflictingSigningIntent) {
		t.Fatal("retired Bid still has a usable Open", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer func() { _ = s.Close() }()
	if _, err := s.SignOpen(t.Context(), &next, nil); err == nil {
		t.Fatal("unsigned startup fence")
	}
	head := protocol.Head{H: h, BlockID: a.LastBlockID}
	block := func(uint64) (common.Hash, error) { return head.BlockID, nil }
	if err := s.CheckHistory(protocol.Head{}, block, load, verify); err == nil {
		t.Fatal("retired node accepted rollback")
	}
	if err := s.CheckHistory(head, block, load, func(signer.SigningRetirement) error { return errors.New("unknown AcceptedID") }); err == nil {
		t.Fatal("wrong acceptance restored signing")
	}
	divergent := head
	divergent.BlockID = common.Hash{9}
	if err := s.CheckHistory(divergent, block, load, verify); err == nil {
		t.Fatal("accepted next-height duty from a different common head")
	}
	if err := s.CheckHistory(head, block, load, verify); err != nil {
		t.Fatal(err)
	}
	requests := []struct {
		name string
		sign func() (protocol.NativeSignature, error)
	}{
		{"Open", func() (protocol.NativeSignature, error) { return s.SignOpen(t.Context(), &signed.Open, nil) }},
		{"Bid", func() (protocol.NativeSignature, error) {
			return s.SignBid(t.Context(), &signed.Open, nil, &protocol.Bid{}, nil, clock(0))
		}},
		{"Selection", func() (protocol.NativeSignature, error) {
			sig, _, err := s.SignSelection(t.Context(), &signed.Open, &signed.Selection, nil, clock(0))
			return sig, err
		}},
		{"Result", func() (protocol.NativeSignature, error) {
			return s.SignResult(t.Context(), protocol.SnapshotSignedRecord(&protocol.Record{Open: signed.Open, Header: r.Public().Header()}), 0)
		}},
		{"Notice", func() (protocol.NativeSignature, error) {
			return s.SignNotice(t.Context(), &protocol.RecoveryNotice{H: protocol.ConsensusHeight(h)})
		}},
	}
	for _, rq := range requests {
		sig, err := rq.sign()
		if err == nil || err.Error() != "height fenced by signer retirement" || len(sig) != 0 {
			t.Fatal(rq.name, err)
		}
	}
	if body, _, err := s.Intent(h, protocol.OpenSigning, signed.Open.Attempt); err != nil || body != nil {
		t.Fatal("retired height reserved")
	}
	if _, err := s.SignOpen(t.Context(), &next, nil); err != nil {
		t.Fatal("unretired intent lost", err)
	}
}
