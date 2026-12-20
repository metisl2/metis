package state

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"slices"
	"testing"

	"github.com/metisl2/metis/protocol"
)

func TestRegisteredListProof(t *testing.T) {
	// Independently generated from 16 padded chunks and a uint256 LE length.
	for _, tc := range []struct {
		ids  []uint64
		root string
	}{
		{nil, "792930bbd5baac43bcc798ee49aa8185ef76bb3b44ba62b91d86ae569e4bb535"},
		{[]uint64{0}, "2ae4cb584bf5dc91f2a614cfbcb7de2fcdbb3f297f2c8c606c18d07261a4a1a7"},
		{[]uint64{0, 2, 17, 64, math.MaxUint64}, "b273b4516ff4e5cdf746b03e9e7c9efd5878476306266ab75a3b81221ef96ca1"},
	} {
		got, err := RegisteredRoot(tc.ids)
		if err != nil || hex.EncodeToString(got[:]) != tc.root {
			t.Fatal(tc.ids, got, err)
		}
	}
	tooMany := make([]uint64, 65)
	for i := range tooMany {
		tooMany[i] = uint64(i)
	}
	for _, ids := range [][]uint64{{2, 0}, {0, 0}, tooMany} {
		if _, err := RegisteredRoot(ids); err == nil {
			t.Fatal(ids)
		}
	}
}

func TestRegisteredZeroLeaf(t *testing.T) {
	p := newKeyRequestState(t)
	m := p.Members[1]
	p.Members = map[uint64]Member{0: m}
	p.Registered = []uint64{0}
	p.LastSequencerIndex = 0
	p.Tree = *New(keyRequestNetwork)
	if err := p.RestoreCommitments(); err != nil {
		t.Fatal(err)
	}
	if !p.keyInUse(m.Key.KeyID) || p.ValidateBid(0, 0) == nil {
		t.Fatal("zero index lost or zero Bond eligible")
	}
	if p.keyInUse(protocol.Hash{99}) {
		t.Fatal("absent key occupied")
	}
	proof, err := p.SnapshotProof(nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := OpenFrontier(keyRequestNetwork, p.Tree.Root(), proof)
	if err != nil {
		t.Fatal(err)
	}
	tree.Track()
	p.Tree = tree
	if err := p.RestoreCommitments(); err != nil {
		t.Fatal(err)
	}
	if err := p.Tree.VerifyOpenings(proof); err != nil {
		t.Fatal(err)
	}
	for i, l := range proof.Leaves {
		if len(l.Data) > 0 {
			proof.Leaves[i].Data = nil
			break
		}
	}
	if p.Tree.VerifyOpenings(proof) == nil {
		t.Fatal("missing preimage accepted")
	}
}

func TestJailDurationBoundary(t *testing.T) {
	p := newKeyRequestState(t)
	m := p.Members[1]
	m.ActiveGwei = 100
	p.Members[1] = m
	p.Custody.BondGwei = 100
	for _, d := range []uint64{0, 1, 300, 301, 600, MaxDurationSeconds, MaxDurationSeconds + 1} {
		if p.parameters(3, [5]uint64{1, d, 0}) != (d <= MaxDurationSeconds) {
			t.Fatal(d)
		}
		if d > MaxDurationSeconds {
			continue
		}
		s, err := p.ApplyDiscipline(1, 0, 1000, protocol.NoReveal)
		if err != nil || !s.IsRegistered(1) {
			t.Fatal(err)
		}
		root := s.Tree.Root()
		deadline := uint64(1000) + d
		if d == 0 && s.Members[1].JailUntil != 0 || d > 0 && (s.Members[1].JailUntil != deadline || len(s.ActiveSequencerIndices(deadline-1)) != 0) {
			t.Fatal(d)
		}
		if !slices.Equal(s.ActiveSequencerIndices(deadline), []uint64{1}) || s.Tree.Root() != root {
			t.Fatal("expiry changed parent", d)
		}
	}
	if _, err := p.ApplyDiscipline(1, 0, math.MaxUint64, protocol.NoReveal); err == nil {
		t.Fatal("wrapped jail")
	}
}

func TestAuctionParameterGroup(t *testing.T) {
	for _, v := range [][5]uint64{{0, 200, 0, 1000, 0}, {100, 0, 1, 1000, 0}, {100, 200, 10001, 1000, 0}, {100, 200, 100, 100, 0}, {100, 200, 1, 99, 1}, {100, 200, 1, 0, 0}, {100, 200, 1, 1000, 2001}, {100, 200, 1, 1000, 5000}} {
		p := newKeyRequestState(t)
		if p.parameters(2, v) || p.MinBond != 1 || p.MaxBondGwei != 10 {
			t.Fatal(v)
		}
	}
	for _, boost := range []uint64{0, 1000, 1999, 2000} {
		p := newKeyRequestState(t)
		for _, slash := range []uint64{0, 100, 10000} {
			if !p.parameters(2, [5]uint64{100, 200, slash, 101, boost}) || p.MaxBondBoostBPS != boost || p.SlashBPS != slash {
				t.Fatal(boost, slash)
			}
		}
	}
}

func TestForceRemovalOrder(t *testing.T) {
	p := newKeyRequestState(t)
	m := p.Members[1]
	m.ActiveGwei = 99
	p.Members[1] = m
	p.MinBond, p.MaxBondGwei, p.Custody.BondGwei = 100, 1000, 99
	top := protocol.HubRequest{Instance: keyRequestNetwork, EnqueuedHeight: 1, Entity: 1, Kind: protocol.TopUp, Applicant: requestOwner, Recipient: requestOwner, GweiAmount: 1}
	remove := protocol.HubRequest{Instance: keyRequestNetwork, EnqueuedHeight: 1, Entity: 1, Kind: protocol.ForceRemoveSequencer, Applicant: requestAdmin}
	for _, pair := range [][2]protocol.HubRequest{{top, remove}, {remove, top}} {
		pair[0].Sequence, pair[1].Sequence = 1, 2
		s, out := consumeKeyRequestBlock(t, p, nil, pair[:]...)
		stays := pair[0].Kind == protocol.TopUp
		if s.IsRegistered(1) != stays || len(out.Deposits) != 1 || out.Deposits[0].Accepted != stays || s.Members[1].Exiting == stays || !p.IsRegistered(1) {
			t.Fatal(pair)
		}
		assertKeyRequestStatus(t, &s, 1, Accepted)
		assertKeyRequestStatus(t, &s, 2, Rejected)
	}
}

func TestLastSequencerAvailability(t *testing.T) {
	p := newKeyRequestState(t)
	m := p.Members[1]
	m.ActiveGwei = 100
	m.JailUntil = 601
	p.Members[1] = m
	p.MinBond, p.MaxBondGwei, p.Custody.BondGwei = 100, 1000, 100
	revoke := protocol.HubRequest{Instance: keyRequestNetwork, Sequence: 1, EnqueuedHeight: 1, Entity: 1, Kind: protocol.RevokeSequencer, Applicant: requestAdmin}
	raise := protocol.HubRequest{Instance: keyRequestNetwork, Sequence: 2, EnqueuedHeight: 1, Entity: 2, Kind: protocol.SetParameters, Applicant: requestAdmin, Values: [5]uint64{101, 200, 1, 1000, 2000}}
	s, _ := consumeKeyRequestBlock(t, p, nil, revoke, raise)
	if len(s.ActiveSequencerIndices(600)) != 0 || len(s.ActiveSequencerIndices(601)) != 1 || s.MinBond != 100 {
		t.Fatal("last recoverable member")
	}
	assertKeyRequestStatus(t, &s, 1, Rejected)
	assertKeyRequestStatus(t, &s, 2, Rejected)
	// A proposal is checked against the final membership, including a later exit.
	m.ActiveGwei = 101
	p.Members[1] = m
	p.Custody.BondGwei = 101
	raise.Sequence = 1
	exit := protocol.HubRequest{Instance: keyRequestNetwork, Sequence: 2, EnqueuedHeight: 1, Entity: 1, Kind: protocol.Exit, Applicant: requestOwner}
	s, _ = consumeKeyRequestBlock(t, p, nil, raise, exit)
	if len(s.Registered) != 0 || s.MinBond != 101 {
		t.Fatal("empty final registration must permit the minimum increase")
	}
	assertKeyRequestStatus(t, &s, 1, Accepted)
	assertKeyRequestStatus(t, &s, 2, Accepted)
}

func TestSparseQualification(t *testing.T) {
	p := newKeyRequestState(t)
	template := p.Members[1]
	p.Tree = *New(keyRequestNetwork)
	must(t, p.storePendingKeySequences(PendingKeySequences{}, 0))
	p.MinBond, p.MaxBondGwei, p.LastSequencerIndex = 100, 1000, 17
	p.Registered = []uint64{0, 2, 17}
	p.Members = make(map[uint64]Member)
	for _, row := range []struct{ index, bond, jail uint64 }{{17, 99, 0}, {2, 100, 1000}, {0, 200, 0}} {
		m := template
		m.Key.KeyID[0] = byte(10 + row.index)
		m.ActiveGwei, m.JailUntil = row.bond, row.jail
		p.Custody.BondGwei += row.bond
		p.Members[row.index] = m
	}
	must(t, p.RestoreCommitments())
	root := p.Tree.Root()
	if !slices.Equal(p.ActiveSequencerIndices(999), []uint64{0}) || !slices.Equal(p.ActiveSequencerIndices(1000), []uint64{0, 2}) || p.Tree.Root() != root {
		t.Fatal("jail boundary or read-only parent")
	}
	request := protocol.HubRequest{Instance: keyRequestNetwork, Sequence: 1, EnqueuedHeight: 1, Applicant: requestOwner, Recipient: requestOwner, Kind: protocol.TopUp, Entity: 17, GweiAmount: 1}
	s, _ := consumeKeyRequestBlock(t, p, nil, request)
	if !slices.Equal(s.ActiveSequencerIndices(1000), []uint64{0, 2, 17}) {
		t.Fatal("top-up")
	}
	raise := protocol.HubRequest{Instance: keyRequestNetwork, Sequence: 2, EnqueuedHeight: 2, Applicant: requestAdmin, Kind: protocol.SetParameters, Entity: 2, Values: [5]uint64{150, 200, 100, 1000, 2000}}
	remove := protocol.HubRequest{Instance: keyRequestNetwork, Sequence: 3, EnqueuedHeight: 2, Applicant: requestAdmin, Kind: protocol.ForceRemoveSequencer, Entity: 17}
	s, _ = consumeKeyRequestBlock(t, s, nil, raise, remove)
	assertKeyRequestStatus(t, &s, 3, Rejected)
	if !slices.Equal(s.ActiveSequencerIndices(1000), []uint64{0}) || !slices.Equal(s.Registered, p.Registered) {
		t.Fatal("threshold changed registration")
	}
	remove.Sequence, remove.EnqueuedHeight = 4, 4
	s, _ = consumeKeyRequestBlock(t, s, nil, remove)
	if !slices.Equal(s.Registered, []uint64{0, 2}) || s.LastSequencerIndex != 17 {
		t.Fatal("removal reused index")
	}
	create := keyRequest(5, protocol.CreateSequencer, 44)
	create.EnqueuedHeight, create.GweiAmount = 5, 150
	s, _ = consumeKeyRequestBlock(t, s, nil, create)
	s, _ = consumeKeyRequestBlock(t, s, []protocol.KeyRevealCommitment{{Sequence: 5, Algorithm: 1, KeyID: create.KeyID}})
	if !slices.Equal(s.Registered, []uint64{0, 2, 18}) || s.LastSequencerIndex != 18 {
		t.Fatal("new index", s.Registered)
	}
}

func TestLastPermanentIndex(t *testing.T) {
	p := newKeyRequestState(t)
	p.LastSequencerIndex = math.MaxUint64 - 1
	must(t, p.RestoreCommitments())
	first := keyRequest(1, protocol.CreateSequencer, 3)
	second := keyRequest(2, protocol.CreateSequencer, 4)
	second.Applicant = requestBeneficiary
	s, _ := consumeKeyRequestBlock(t, p, nil, first, second)
	s, _ = consumeKeyRequestBlock(t, s, []protocol.KeyRevealCommitment{
		{Sequence: 1, Algorithm: 1, KeyID: first.KeyID},
		{Sequence: 2, Algorithm: 1, KeyID: second.KeyID},
	})
	assertKeyRequestStatus(t, &s, 1, Accepted)
	assertRejection(t, &s, 2, 6, "INDEX_EXHAUSTED")
	if s.LastSequencerIndex != math.MaxUint64 || !slices.Equal(s.Registered, []uint64{1, math.MaxUint64}) || s.Members[math.MaxUint64].Key.KeyID != first.KeyID {
		t.Fatal("last allocation", s.Registered)
	}
	s, _ = consumeKeyRequestBlock(t, s, nil, keyRequest(3, protocol.CreateSequencer, 5))
	assertRejection(t, &s, 3, 6, "INDEX_EXHAUSTED")
	next, _, err := s.BeginNormal(&protocol.Bid{SequencerIndex: math.MaxUint64, Amount: 0}, 4)
	must(t, err)
	ctx := keyRequestContext(&s)
	ctx.ExecutionHeight = 4
	_, err = next.EndNormal(ctx, &protocol.Bid{SequencerIndex: math.MaxUint64, Amount: 0}, nil)
	must(t, err)
	if next.Custody.BondGwei != 100 || next.LastSequencerIndex != math.MaxUint64 {
		t.Fatal("settlement after exhaustion")
	}
}

func TestOpeningIgnoresRetiredMembers(t *testing.T) {
	p := newKeyRequestState(t)
	template := p.Members[1]
	p.Members = make(map[uint64]Member)
	p.Registered = nil
	p.Tree = *New(keyRequestNetwork)
	must(t, p.storePendingKeySequences(PendingKeySequences{}, 0))
	var fullLeaves int
	for i := range uint64(1025) {
		m := template
		binary.LittleEndian.PutUint64(m.Key.KeyID[:], i+2)
		if i < 64 {
			m.ActiveGwei, m.JailUntil = 1, 1000
			p.Registered = append(p.Registered, i)
			p.Custody.BondGwei++
		} else {
			m.Exiting, m.Exited = true, true
		}
		p.Members[i], p.LastSequencerIndex = m, i
		must(t, p.putMember(i, m))
		switch i + 1 {
		case 1, 16, 17, 63, 64, 65, 1024, 1025:
		default:
			continue
		}
		must(t, p.commitConfig())
		must(t, p.CommitLedger())
		root := p.Tree.Root()
		parent, err := p.WitnessParent(nil)
		must(t, err)
		interval, err := parent.QualificationInterval(1000)
		must(t, err)
		if len(parent.Members) != len(p.Registered) || len(interval.Witness.Members) != len(p.Registered) ||
			len(parent.ActiveSequencerIndices(999)) != 0 || !slices.Equal(interval.Public.Active, p.Registered) || interval.Public.PostRoot != root {
			t.Fatal("qualification at allocation count", i+1)
		}
		proof, err := parent.SnapshotProof(nil)
		must(t, err)
		if i == 63 {
			fullLeaves = len(proof.Leaves)
		} else if i > 63 && len(proof.Leaves) != fullLeaves {
			t.Fatal("unrelated history enlarged the opened set", i+1, len(proof.Leaves), fullLeaves)
		}
		t.Logf("allocated=%d registered=%d leaves=%d", i+1, len(parent.Members), len(proof.Leaves))
	}
}
