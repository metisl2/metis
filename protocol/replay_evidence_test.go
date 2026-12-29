package protocol

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/testarchive"
)

func TestReplayIdentityAndPublication(t *testing.T) {
	a, b, c := common.Hash{1}, common.Hash{2}, common.Hash{3}
	published := a
	for i, row := range []struct {
		kind       CommitResult
		plan, want common.Hash
		update     bool
	}{
		{NoReveal, b, a, true}, {InvalidPayload, b, a, true}, {Normal, b, b, true},
		{Normal, b, b, false}, {Normal, c, c, true}, {Normal, c, c, false},
	} {
		h := uint64(101 + i)
		build := AuctionBuild{Open: Open{Height: h, Parent: Head{H: h - 1}, PublicationPlan: row.plan}}
		r := PublicReplay{body: ResultBody{build}, header: ResultHeader{Height: h, Kind: uint8(row.kind)}}
		if err := r.CheckIdentity(h); err != nil {
			t.Fatal(err)
		}
		if update, next := r.Publication(published); update != row.update || next != row.want {
			t.Fatalf("H%d: UPDATE %t, published %x", h, update, next)
		}
		published = row.want
		if r.CheckIdentity(h+1) == nil {
			t.Fatal("record accepted under another height")
		}
		for _, change := range []func(*AuctionBuild){
			func(b *AuctionBuild) { b.Open.Height++ },
			func(b *AuctionBuild) { b.Open.Parent.H-- },
			func(b *AuctionBuild) { b.Open.Parent.BlockID[0]++ },
			func(b *AuctionBuild) { b.Open.NetworkInstanceID[0]++ },
			func(b *AuctionBuild) { b.Open.ExecutionTime++ },
		} {
			wrong := build
			change(&wrong)
			r.body = ResultBody{wrong}
			if r.CheckIdentity(h) == nil {
				t.Fatal("header accepted with inconsistent context")
			}
		}
	}
}

func TestReplayHistoricalRoles(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestConsecutiveKeyRotations.json")
	record, err := DecodeRecord(raw[1])
	if err != nil {
		t.Fatal(err)
	}
	r, err := record.PublicReplay()
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.Obligations()
	if err != nil || len(a.Roles()) != 2 || len(a.Reveals()) != 2 {
		t.Fatal(err)
	}
	roles, pops := a.Roles(), a.Reveals()
	clear(roles)
	clear(pops)
	if a.Roles()[0].KeyID == (Hash{}) || a.Reveals()[0].Commitment() != record.KeyRevealWitnesses[0].Reveal {
		t.Fatal("mutable obligations")
	}
	network := NetworkInstanceID(record.Header.NetworkInstanceID)
	signatures := record.RawSignatures()
	for i, purpose := range []SigningPurpose{BidSigning, ResultSigning} {
		statement := a.Roles()[i]
		if statement.Purpose != purpose || statement.Entity != 0 || statement.KeyID != record.SignerKeys[i].ID(network) ||
			statement.Height != 2 || statement.ParentRoot != record.Open.Parent.ConsensusRoot || statement.ParentID != record.Header.ParentID {
			t.Fatalf("incorrect historical role %d", i)
		}
		if err := SignaturePolicyFor(1).VerifyDigest(statement.Digest, signatures[i], record.SignerKeys[i]); err != nil {
			t.Fatalf("opening %d: %v", i, err)
		}
	}
	bidder, validator := record.SignerKeys[0].Record(network), record.SignerKeys[1].Record(network)
	if err := record.ValidateSignerKeys(network, bidder, validator); err != nil {
		t.Fatal(err)
	}
	if record.ValidateSignerKeys(network, validator, bidder) == nil {
		t.Fatal("swapped Bid/Result openings")
	}
	reveals := record.KeyRevealWitnesses
	rotated := KeyRecord{Algorithm: reveals[0].Reveal.Algorithm, KeyID: reveals[0].Reveal.KeyID}
	if record.ValidateSignerKeys(network, bidder, rotated) == nil {
		t.Fatal("successor key accepted as parent Validator")
	}
	if err := r.VerifyKeyRevealWitnesses(SignaturePolicyFor(1), network, reveals); err != nil {
		t.Fatal(err)
	}
	if err := r.VerifyKeyRevealWitnesses(SignaturePolicyFor(1), network, []KeyRevealSidecar{reveals[1], reveals[0]}); !errors.Is(err, ErrKeyRevealUnavailable) {
		t.Fatalf("reordered reveals: %v", err)
	}
}

func TestReplayFirstFault(t *testing.T) {
	raw := testarchive.Records(t, "../spec/testvectors/requests/TestInvalidKeyReveal.json")
	record, err := DecodeRecord(raw[2])
	if err != nil {
		t.Fatal(err)
	}
	r, err := record.PublicReplay()
	if err != nil {
		t.Fatal(err)
	}
	network := NetworkInstanceID(record.Header.NetworkInstanceID)
	policy := SignaturePolicyFor(1)
	witnesses := record.KeyRevealWitnesses
	if err := r.VerifyKeyRevealWitnesses(policy, network, witnesses); err != nil {
		t.Fatal(err)
	}
	last := witnesses[15]
	substitute := last
	substitute.Proof = bytes.Clone(last.Proof)
	substitute.Proof[0] ^= 1
	if r.VerifyKeyRevealWitnesses(policy, network, witnesses[:15]) == nil ||
		!errors.Is(r.VerifyKeyRevealWitnesses(policy, network, append(witnesses[:15:15], substitute)), ErrKeyRevealUnavailable) {
		t.Fatal("missing or substituted proof establishes a penalty")
	}
	build, _ := r.body.Auction()
	for _, tc := range []struct {
		stage KeyRevealFaultStage
		count int
		last  KeyRevealOutcome
	}{
		{KeyRevealFaultSequence, 1, KeyRevealValid}, {KeyRevealFaultCursor, 1, KeyRevealValid},
		{KeyRevealFaultStatus, 1, KeyRevealValid}, {KeyRevealFaultKeyID, 1, KeyRevealValid},
		{KeyRevealFaultAlgorithm, 1, KeyRevealValid}, {KeyRevealFaultPublicKey, 2, KeyRevealInvalidPublicKey},
		{KeyRevealFaultPoP, 2, KeyRevealInvalidPoP},
	} {
		build.Decision.Evidence.Data = KeyRevealFaultLocator{Index: 1, Stage: tc.stage}
		record.Decision = build.Decision
		record.Header.BodyRoot, err = record.BodyRoot()
		if err != nil {
			t.Fatal(err)
		}
		f, err := record.NativeReplay()
		if err != nil {
			t.Fatal(err)
		}
		r = f.Public()
		if len(r.reveals) != tc.count || !slices.Equal(r.reveals, f.invalidLayout.reveals[:tc.count]) ||
			&r.reveals[0] == &f.invalidLayout.reveals[0] {
			t.Fatal("public projection retained a private commitment list")
		}
		list, err := r.KeyRevealAuthStatements()
		if err != nil || len(list) != tc.count || list[0].Outcome != KeyRevealValid || list[tc.count-1].Outcome != tc.last {
			t.Fatalf("stage %d: %v count=%d", tc.stage, err, len(list))
		}
		for i, s := range list {
			if s.Commitment() != witnesses[i].Reveal || !s.MatchPreimages(&witnesses[i]) || s.MatchPreimages(nil) {
				t.Fatalf("stage %d opening %d differs", tc.stage, i)
			}
		}
		if tc.count == 2 && r.VerifyKeyRevealWitnesses(policy, network, witnesses[:2]) == nil {
			t.Fatal("declared failure accepted for a valid reveal")
		}
	}
}
