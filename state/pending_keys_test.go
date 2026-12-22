package state

import (
	"encoding/binary"
	"errors"

	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
)

var (
	keyRequestNetwork  = protocol.NetworkInstanceID{1}
	requestOwner       = common.Address{1}
	requestAdmin       = common.Address{2}
	requestBeneficiary = common.Address{3}
)

func newKeyRequestState(t *testing.T) BidState {
	t.Helper()
	s := BidState{
		Schedule: testkeys.Schedule,
		MinBond:  1, MaxBondGwei: 10, MaxBid: 100, HasSequencerIndex: true, LastSequencerIndex: 1, Registered: []uint64{1}, Execution: protocol.ExecutionParameters{TargetGasLimit: 60000000, MaxTransactions: 4096, MaxCandidateBytes: 1048576}, KeyRevealTimeout: 256,
		ValidatorKey: protocol.KeyRecord{Algorithm: 1, KeyID: [32]byte{1}},
		Tree:         *New(keyRequestNetwork),
		Members: map[uint64]Member{
			1: {Key: protocol.KeyRecord{Algorithm: 1, KeyID: [32]byte{2}}, Owner: Address(requestOwner), Beneficiary: Address(requestBeneficiary), Permission: true},
		},
	}
	if err := s.storePendingKeySequences(PendingKeySequences{}, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreCommitments(); err != nil {
		t.Fatal(err)
	}
	return s
}

func keyRequest(sequence uint64, kind protocol.RequestKind, key byte) protocol.HubRequest {
	r := protocol.HubRequest{EnqueuedExecutionTime: 1, Instance: keyRequestNetwork, Sequence: sequence, Kind: kind,
		EnqueuedHeight: 1, Applicant: requestOwner, KeyID: [32]byte{key}}
	switch kind {
	case protocol.CreateSequencer:
		r.Recipient, r.Beneficiary, r.GweiAmount = requestOwner, requestBeneficiary, 100
	case protocol.SetSequencerKey:
		r.Entity = 1
	case protocol.AppointValidator:
		r.Applicant, r.Recipient = requestAdmin, requestBeneficiary
	}
	return r
}

func keyRequestContext(parent *BidState) RequestContext {
	return RequestContext{Instance: keyRequestNetwork, Height: parent.ConsumedSequence + 1, Hub: protocol.RequestHubAddress(), Parent: parent,
		SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Version)}
}

func consumeKeyRequestBlock(t *testing.T, parent BidState, reveals []protocol.KeyRevealCommitment, requests ...protocol.HubRequest) (BidState, EndBlockResolution) {
	t.Helper()
	ctx := keyRequestContext(&parent)
	if err := ctx.ApplyFinalizedKeyReveals(reveals, nil); err != nil {
		t.Fatal(err)
	}
	next := parent.beginHeight()
	outcomes, err := next.consumeRequests(ctx, requests)
	if err != nil {
		t.Fatal(err)
	}
	return next, outcomes
}

func assertKeyRequestStatus(t *testing.T, s *BidState, sequence uint64, want uint8) {
	t.Helper()
	r, ok := s.Request(sequence)
	if !ok || r.Status != want {
		t.Fatalf("request %d status %d, want %d", sequence, r.Status, want)
	}
}

func assertRejection(t *testing.T, s *BidState, seq uint64, want byte, label string) {
	t.Helper()
	r, ok := s.Request(seq)
	if !ok || r.Status != Rejected || byte(r.RejectionReason) != want || r.RejectionReason.String() != label {
		t.Fatalf("request %d: got status %d reason %d, want rejected %s", seq, r.Status, r.RejectionReason, label)
	}
	raw, err := nativeCodec.MarshalSSZ(&r)
	if err != nil || len(raw) != 155 || raw[154] != want {
		t.Fatalf("request %d reason encoding: %v, %d bytes", seq, err, len(raw))
	}
}

func TestKeyRejectionPriority(t *testing.T) {
	s := newKeyRequestState(t)
	s.MinBond = 3
	if err := s.RestoreCommitments(); err != nil {
		t.Fatal(err)
	}
	wrongOwner := keyRequest(1, protocol.SetSequencerKey, 1)
	wrongOwner.Applicant = requestBeneficiary
	used := keyRequest(2, protocol.CreateSequencer, 1)
	used.GweiAmount = 1
	low := keyRequest(3, protocol.CreateSequencer, 9)
	low.GweiAmount = 1
	next, _ := consumeKeyRequestBlock(t, s, nil, wrongOwner, used, low)
	assertRejection(t, &next, 1, 7, "ROLE_NOT_ELIGIBLE")
	assertRejection(t, &next, 2, 3, "KEY_IN_USE")
	assertRejection(t, &next, 3, 4, "BOND_BELOW_MINIMUM")
	for i := uint64(2); i <= 64; i++ {
		m := s.Members[1]
		m.Key.KeyID = protocol.Hash{byte(i + 1)}
		s.Members[i] = m
		s.Registered = append(s.Registered, i)
	}
	s.LastSequencerIndex = 64
	if err := s.RestoreCommitments(); err != nil {
		t.Fatal(err)
	}
	used.Sequence = 1
	full, _ := consumeKeyRequestBlock(t, s, nil, used)
	assertRejection(t, &full, 1, 2, "REGISTRATION_FULL")
}

func TestMixedPendingKeyCapacity(t *testing.T) {
	s := newKeyRequestState(t)
	for range 4 {
		var requests []protocol.HubRequest
		for range 16 {
			seq := s.ConsumedSequence + uint64(len(requests)) + 1
			if seq == 64 {
				break
			}
			r := keyRequest(seq, protocol.CreateSequencer, byte(seq+2))
			r.Applicant = common.Address{byte(seq + 10)}
			if seq == 1 {
				r = keyRequest(seq, protocol.SetSequencerKey, 3)
			}
			requests = append(requests, r)
		}
		s, _ = consumeKeyRequestBlock(t, s, nil, requests...)
	}
	assertPendingKeyCount(t, &s, 63)
	s, _ = consumeKeyRequestBlock(t, s, nil, keyRequest(64, protocol.AppointValidator, 90))
	assertPendingKeyCount(t, &s, 64)
	s, _ = consumeKeyRequestBlock(t, s, nil,
		keyRequest(65, protocol.CreateSequencer, 91),
		keyRequest(66, protocol.SetSequencerKey, 92),
		keyRequest(67, protocol.AppointValidator, 93),
		keyRequest(68, protocol.AppointValidator, 1))
	assertRejection(t, &s, 65, 1, "PENDING_KEY_FULL")
	for _, seq := range []uint64{66, 67} {
		assertRejection(t, &s, seq, 5, "PENDING_REQUEST_EXISTS")
	}
	assertKeyRequestStatus(t, &s, 68, Accepted)
	assertPendingKeyCount(t, &s, 64)
}

func assertPendingKeyCount(t *testing.T, s *BidState, want uint64) {
	t.Helper()
	if count, err := s.PendingKeyCount(); err != nil || count != want {
		t.Fatalf("pending count %d, want %d: %v", count, want, err)
	}
}

func TestPendingKeyAdmissionAndRevealResolutions(t *testing.T) {
	initial := newKeyRequestState(t)
	sameValidatorKey := keyRequest(8, protocol.AppointValidator, 1)
	sameValidatorKey.Recipient = common.Address{4}
	pending, outcomes := consumeKeyRequestBlock(t, initial, nil,
		keyRequest(1, protocol.CreateSequencer, 3),
		keyRequest(2, protocol.CreateSequencer, 4),
		keyRequest(3, protocol.SetSequencerKey, 2),
		keyRequest(4, protocol.AppointValidator, 2),
		keyRequest(5, protocol.CreateSequencer, 1),
		keyRequest(6, protocol.SetSequencerKey, 3),
		keyRequest(7, protocol.AppointValidator, 4),
		sameValidatorKey,
		keyRequest(9, protocol.AppointValidator, 5),
	)
	for _, sequence := range []uint64{2, 3, 4, 5, 9} {
		assertKeyRequestStatus(t, &pending, sequence, Rejected)
	}
	assertKeyRequestStatus(t, &pending, 8, Accepted)
	assertPendingKeyCount(t, &pending, 3)
	if pending.Validator != Address(sameValidatorKey.Recipient) || pending.ValidatorKey != initial.ValidatorKey {
		t.Fatal("beneficiary-only request changed the current validator key")
	}
	if seq, err := pending.PendingValidatorKey(); err != nil || seq != 7 {
		t.Fatalf("beneficiary-only appointment displaced the pending request: %d, %v", seq, err)
	}
	want := []KeyRevealFeeResolution{
		{1, KeyRevealFeeAdmit}, {2, KeyRevealFeeReject}, {3, KeyRevealFeeReject},
		{4, KeyRevealFeeReject}, {5, KeyRevealFeeReject}, {6, KeyRevealFeeAdmit},
		{7, KeyRevealFeeAdmit}, {8, KeyRevealFeeReject}, {9, KeyRevealFeeReject},
	}
	if !slices.Equal(outcomes.KeyRevealFees, want) {
		t.Fatalf("admission fee resolutions %+v, want %+v", outcomes.KeyRevealFees, want)
	}
	if len(outcomes.Deposits) != 2 || outcomes.Deposits[0].Request.Sequence != 2 || outcomes.Deposits[0].Accepted ||
		outcomes.Deposits[1].Request.Sequence != 5 || outcomes.Deposits[1].Accepted {
		t.Fatalf("creation rejection deposits %+v", outcomes.Deposits)
	}
	reveals := []protocol.KeyRevealCommitment{
		{Sequence: 1, Algorithm: 1, KeyID: [32]byte{3}},
		{Sequence: 6, Algorithm: 1, KeyID: [32]byte{3}},
		{Sequence: 7, Algorithm: 1, KeyID: [32]byte{4}},
	}
	next, outcomes := consumeKeyRequestBlock(t, pending, reveals)
	assertKeyRequestStatus(t, &next, 1, Accepted)
	assertRejection(t, &next, 6, 3, "KEY_IN_USE")
	rec, _ := next.Request(6)
	if rec.PendingSinceH != 1 || rec.ExpiresAtH != 257 {
		t.Fatal("activation rejection lost its original deadline", rec)
	}
	assertKeyRequestStatus(t, &next, 7, Accepted)
	assertPendingKeyCount(t, &next, 0)
	if member := next.Members[2]; !member.Permission || member.Key.KeyID != ([32]byte{3}) || next.Custody.BondGwei != 100 {
		t.Fatalf("new sequencer member %+v, custody %+v", member, next.Custody)
	}
	if next.Members[1].Key != initial.Members[1].Key || next.Validator != Address(requestBeneficiary) {
		t.Fatal("business-rejected rotation changed the active key or appointment lost its fixed beneficiary")
	}
	want = []KeyRevealFeeResolution{{1, KeyRevealFeeSettle}, {6, KeyRevealFeeSettle}, {7, KeyRevealFeeSettle}}
	if !slices.Equal(outcomes.KeyRevealFees, want) || len(outcomes.Deposits) != 1 || !outcomes.Deposits[0].Accepted {
		t.Fatalf("reveal resolution %+v; want fees %+v and an accepted creation", outcomes, want)
	}
}

func TestPendingRotationOwnershipAndExit(t *testing.T) {
	nominee := common.Address{4}
	initial := newKeyRequestState(t)
	nominate := keyRequest(2, protocol.NominateOwner, 0)
	nominate.Entity, nominate.Recipient = 1, nominee
	pending, resolution := consumeKeyRequestBlock(t, initial, nil, keyRequest(1, protocol.SetSequencerKey, 3), nominate)
	if !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeAdmit}}) {
		t.Fatal("nomination cancelled pending rotation")
	}
	accept := keyRequest(3, protocol.AcceptOwner, 0)
	accept.Entity, accept.Applicant, accept.Values[0] = 1, nominee, nominate.Sequence
	next, resolution := consumeKeyRequestBlock(t, pending, nil, accept, keyRequest(4, protocol.SetSequencerKey, 4))
	assertKeyRequestStatus(t, &next, 1, Cancelled)
	assertKeyRequestStatus(t, &next, 3, Accepted)
	assertKeyRequestStatus(t, &next, 4, Rejected)
	if next.Members[1].Owner != Address(nominee) || !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeRefundTip}, {4, KeyRevealFeeReject}}) {
		t.Fatalf("handover state %+v, resolution %+v", next.Members[1], resolution)
	}
	revealed, revealResolution := consumeKeyRequestBlock(t, pending,
		[]protocol.KeyRevealCommitment{{Sequence: 1, Algorithm: 1, KeyID: [32]byte{3}}}, accept)
	assertKeyRequestStatus(t, &revealed, 1, Accepted)
	assertKeyRequestStatus(t, &revealed, 3, Accepted)
	assertPendingKeyCount(t, &revealed, 0)
	if revealed.Members[1].Owner != Address(nominee) || revealed.Members[1].Key.KeyID != ([32]byte{3}) ||
		!slices.Equal(revealResolution.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeSettle}}) {
		t.Fatalf("ownership acceptance duplicated same-height reveal settlement: %+v", revealResolution)
	}

	nominateBack := keyRequest(5, protocol.NominateOwner, 0)
	nominateBack.Entity, nominateBack.Applicant, nominateBack.Recipient = 1, nominee, requestOwner
	next, _ = consumeKeyRequestBlock(t, next, nil, nominateBack)
	acceptBack := keyRequest(6, protocol.AcceptOwner, 0)
	acceptBack.Entity, acceptBack.Values[0] = 1, nominateBack.Sequence
	next, resolution = consumeKeyRequestBlock(t, next, nil, acceptBack)
	assertKeyRequestStatus(t, &next, 1, Cancelled)
	assertPendingKeyCount(t, &next, 0)
	if next.Members[1].Owner != Address(requestOwner) || len(resolution.KeyRevealFees) != 0 {
		t.Fatalf("return to original owner affected previous cancellation: %+v", resolution)
	}
	exit := keyRequest(3, protocol.Exit, 0)
	exit.Entity = 1
	next, resolution = consumeKeyRequestBlock(t, pending, nil, exit)
	assertKeyRequestStatus(t, &next, 1, Cancelled)
	if !next.Members[1].Exiting || !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeRefundTip}}) {
		t.Fatalf("exit state %+v, resolution %+v", next.Members[1], resolution)
	}
	next, resolution = consumeKeyRequestBlock(t, pending, []protocol.KeyRevealCommitment{{Sequence: 1, Algorithm: 1, KeyID: [32]byte{3}}}, exit)
	assertKeyRequestStatus(t, &next, 1, Accepted)
	if !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeSettle}}) {
		t.Fatalf("exit duplicated same-height reveal resolution: %+v", resolution)
	}
}

func TestDisciplineDoesNotCancelPendingRotation(t *testing.T) {
	initial := newKeyRequestState(t)
	member := initial.Members[1]
	member.ActiveGwei, initial.MaxBondGwei = 15, 100
	initial.Members[1] = member
	initial.Custody.BondGwei, initial.MinBond, initial.SlashBPS = 15, 10, 4500
	if err := initial.RestoreCommitments(); err != nil {
		t.Fatal(err)
	}
	revoke := keyRequest(2, protocol.RevokeSequencer, 0)
	revoke.Entity, revoke.Applicant = 1, requestAdmin
	pending, resolution := consumeKeyRequestBlock(t, initial, nil, keyRequest(1, protocol.SetSequencerKey, 3), revoke)
	assertKeyRequestStatus(t, &pending, 2, Rejected)
	if !pending.Members[1].Permission || !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeAdmit}}) {
		t.Fatal("revocation did not preserve the pending rotation")
	}
	for _, kind := range []protocol.CommitResult{protocol.NoReveal, protocol.InvalidPayload} {
		next, err := pending.ApplyDiscipline(1, 0, 10, kind)
		if err != nil {
			t.Fatal(err)
		}
		if kind == protocol.InvalidPayload && (next.Members[1].Exiting || next.Members[1].ActiveGwei != 8 || !next.Members[1].SlashRestricted) {
			t.Fatal("test did not slash the member below MinBond")
		}
		assertKeyRequestStatus(t, &next, 1, PendingKey)
		assertPendingKeyCount(t, &next, 1)
		if sequence, err := next.PendingRotationBySequencer(1); sequence != 1 || err != nil {
			t.Fatalf("discipline outcome %v changed pending index: %d, %v", kind, sequence, err)
		}
		activated, actions := consumeKeyRequestBlock(t, next, []protocol.KeyRevealCommitment{{Sequence: 1, KeyID: protocol.Hash{3}, Algorithm: 1}})
		m := activated.Members[1]
		assertKeyRequestStatus(t, &activated, 1, Accepted)
		if m.Key.KeyID != (protocol.Hash{3}) || m.Discipline != next.Members[1].Discipline || !slices.Equal(actions.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeSettle}}) {
			t.Fatal("rotation changed discipline or settled twice", m, actions)
		}
	}
}

func TestPendingKeyHistoricalDecoder(t *testing.T) {
	parent := newKeyRequestState(t)
	req := keyRequest(1, protocol.CreateSequencer, 3)
	pending, _ := consumeKeyRequestBlock(t, parent, nil, req)
	root := pending.Tree.Root()
	for _, activation := range []uint64{2, 1} {
		plan, err := protocol.NewSchedule(1, 0, []protocol.ProtocolUpgrade{{Timestamp: activation, Version: 2}})
		if err != nil {
			t.Fatal(err)
		}
		pending.Schedule = plan
		got, err := pending.PendingKeyRequest(1)
		if activation == 1 && err == nil || activation == 2 && (err != nil || got != req) || pending.Tree.Root() != root {
			t.Fatalf("pending key at activation %d: %+v, %v", activation, got, err)
		}
	}
}

func TestPendingKeyCapacityAndFeeResolutionLimit(t *testing.T) {
	makeCreation := func(sequence uint64) protocol.HubRequest {
		r := keyRequest(sequence, protocol.CreateSequencer, 0)
		binary.LittleEndian.PutUint64(r.Applicant[:], sequence)
		binary.LittleEndian.PutUint64(r.KeyID[:], sequence+2)
		return r
	}
	pending := newKeyRequestState(t)
	for range MaxPendingKeyRequests / protocol.MaxRequestPrefix {
		var requests [protocol.MaxRequestPrefix]protocol.HubRequest
		for i := range requests {
			requests[i] = makeCreation(pending.ConsumedSequence + uint64(i) + 1)
		}
		var resolution EndBlockResolution
		pending, resolution = consumeKeyRequestBlock(t, pending, nil, requests[:]...)
		if len(resolution.KeyRevealFees) != len(requests) || len(resolution.Deposits) != 0 {
			t.Fatalf("wrong admission actions before capacity: %+v", resolution)
		}
	}
	assertPendingKeyCount(t, &pending, MaxPendingKeyRequests)
	setback := uint64(MaxPendingKeyRequests + 1)
	pending, resolution := consumeKeyRequestBlock(t, pending, nil, makeCreation(setback))
	assertKeyRequestStatus(t, &pending, setback, Rejected)
	assertPendingKeyCount(t, &pending, MaxPendingKeyRequests)
	if !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{setback, KeyRevealFeeReject}}) {
		t.Fatalf("capacity rejection resolutions %+v", resolution)
	}
	if !slices.Equal(resolution.Deposits, []protocol.DepositResolution{{Request: makeCreation(setback)}}) {
		t.Fatalf("capacity rejection bond resolutions %+v", resolution.Deposits)
	}
	var reveals [protocol.MaxKeyRevealsPerCandidate]protocol.KeyRevealCommitment
	var requests [protocol.MaxRequestPrefix]protocol.HubRequest
	var want []KeyRevealFeeResolution
	for i := range reveals {
		sequence := uint64(i) + 1
		r := makeCreation(sequence)
		reveals[i] = protocol.KeyRevealCommitment{Sequence: r.Sequence, Algorithm: 1, KeyID: r.KeyID}
		want = append(want, KeyRevealFeeResolution{r.Sequence, KeyRevealFeeSettle})
	}
	for i := range requests {
		requests[i] = makeCreation(pending.ConsumedSequence + uint64(i) + 1)
		want = append(want, KeyRevealFeeResolution{requests[i].Sequence, KeyRevealFeeAdmit})
	}
	next, resolution := consumeKeyRequestBlock(t, pending, reveals[:], requests[:]...)
	if len(resolution.KeyRevealFees) != 32 || !slices.Equal(resolution.KeyRevealFees, want) || len(resolution.Deposits) != protocol.MaxKeyRevealsPerCandidate {
		t.Fatalf("resolutions of mixed prefix %+v", resolution)
	}
	assertPendingKeyCount(t, &next, MaxPendingKeyRequests)
	if _, err := next.AuditLedger(); err != nil {
		t.Fatal(err)
	}
}

func TestPendingKeyIndexWitnessAndSnapshot(t *testing.T) {
	initial := newKeyRequestState(t)
	request := keyRequest(1, protocol.SetSequencerKey, 3)
	absent, err := initial.SnapshotProof(nil)
	if err != nil {
		t.Fatal(err)
	}
	incomplete := initial
	incomplete.Tree, err = OpenFrontier(keyRequestNetwork, initial.Tree.Root(), absent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := incomplete.consumeRequests(keyRequestContext(&initial), []protocol.HubRequest{request}); err == nil || !strings.Contains(err.Error(), "missing native witness path") {
		t.Fatalf("missing index proof returned %v", err)
	}
	traced := initial
	traced.Tree.Track()
	pending, _ := consumeKeyRequestBlock(t, traced, nil, request)
	proof, err := initial.SnapshotProof(&pending)
	if err != nil {
		t.Fatal(err)
	}
	replay := initial
	replay.Tree, err = OpenFrontier(keyRequestNetwork, initial.Tree.Root(), proof)
	if err != nil {
		t.Fatal(err)
	}
	replay, _ = consumeKeyRequestBlock(t, replay, nil, request)
	if replay.Tree.Root() != pending.Tree.Root() {
		t.Fatal("authenticated index absence yielded a different successor")
	}
	pending, _ = consumeKeyRequestBlock(t, pending, nil, keyRequest(2, protocol.AppointValidator, 4))
	t.Run("above candidate limit", func(t *testing.T) {
		var requests []protocol.HubRequest
		for seq := uint64(3); seq <= 17; seq++ {
			r := keyRequest(seq, protocol.CreateSequencer, byte(seq+2))
			r.Applicant = common.Address{byte(seq + 10)}
			requests = append(requests, r)
		}
		valid, _ := consumeKeyRequestBlock(t, pending, nil, requests...)
		restored := valid
		if err := restored.RestoreLedger(valid.Tree.LedgerLeaves(), valid.Tree.Root()); err != nil {
			t.Fatal(err)
		}
		assertPendingKeyCount(t, &restored, 17)
	})
	for _, tc := range []struct {
		name string
		edit func(*Tree) error
	}{
		{"missing index", func(tree *Tree) error {
			tree.removeTyped(PendingRotationBySequencerNamespace, indexKey(1))
			return nil
		}},
		{"misdirected index", func(tree *Tree) error {
			tree.removeTyped(PendingRotationBySequencerNamespace, indexKey(1))
			seq := uint64(1)
			return storeLedgerValue(tree, PendingRotationBySequencerNamespace, indexKey(2), &seq)
		}},
		{"missing enumeration", func(tree *Tree) error {
			tree.removeTyped(PendingKeySequencesNamespace, nil)
			return nil
		}},
		{"omitted sequence", func(tree *Tree) error {
			return storeLedgerValue(tree, PendingKeySequencesNamespace, nil, &PendingKeySequences{})
		}},
		{"duplicate sequence", func(tree *Tree) error {
			return storeLedgerValue(tree, PendingKeySequencesNamespace, nil, &PendingKeySequences{1, 1})
		}},
		{"descending sequence", func(tree *Tree) error {
			return storeLedgerValue(tree, PendingKeySequencesNamespace, nil, &PendingKeySequences{2, 1})
		}},
		{"mismatched deadline", func(tree *Tree) error {
			record := readItem[PendingKeyRecord](tree, PendingKeyNamespace, 1)
			record.ExpiresAtH--
			return storeItem(tree, PendingKeyNamespace, 1, &record)
		}},

		{"wrong count", func(tree *Tree) error {
			return storeLedgerValue(tree, PendingKeyCountNamespace, nil, new(uint64))
		}},
		{"count exceeds capacity", func(tree *Tree) error {
			count := uint64(MaxPendingKeyRequests + 1)
			if err := storeLedgerValue(tree, PendingKeyCountNamespace, nil, &count); err != nil {
				return err
			}
			// An inconsistent sequence list would also fail snapshot restoration.
			// Check the count independently before exercising the full audit.
			invalid := BidState{Tree: *tree}
			if _, err := invalid.PendingKeyCount(); err == nil {
				return errors.New("accepted more than 64 pending keys")
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := pending
			if err := tc.edit(&invalid.Tree); err != nil {
				t.Fatal(err)
			}
			if _, err := invalid.AuditLedger(); err == nil {
				t.Fatal("audit accepted corrupted state")
			}
			restored := pending
			if err := restored.RestoreLedger(invalid.Tree.LedgerLeaves(), invalid.Tree.Root()); err == nil || restored.Tree.Root() != pending.Tree.Root() {
				t.Fatalf("corrupt snapshot restored or changed live state: %v", err)
			}
		})
	}
}

func TestPendingKeyDeadline(t *testing.T) {
	initial := newKeyRequestState(t)
	initial.KeyRevealTimeout = 3
	ctx := keyRequestContext(&initial)
	ctx.Height = 10
	request := keyRequest(1, protocol.SetSequencerKey, 3)
	pending := initial
	outcomes, err := pending.consumeRequests(ctx, []protocol.HubRequest{request})
	if err != nil || !slices.Equal(outcomes.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeAdmit}}) {
		t.Fatalf("backlogged request admission: %+v, %v", outcomes, err)
	}
	rec, _ := pending.Request(1)
	if rec.PendingSinceH != 10 || rec.ExpiresAtH != 13 {
		t.Fatalf("request deadline must use CL admission height: %+v", rec)
	}
	ctx.Parent = &pending
	reveal := protocol.KeyRevealCommitment{Sequence: 1, Algorithm: 1, KeyID: request.KeyID}
	for _, tc := range []struct {
		height  uint64
		expired bool
	}{{12, false}, {13, true}, {14, true}} {
		ctx.Height = tc.height
		err := ctx.ApplyFinalizedKeyReveals([]protocol.KeyRevealCommitment{reveal}, nil)
		var fault *KeyRevealFault
		if tc.expired {
			if !errors.As(err, &fault) || fault.Locator.Stage != protocol.KeyRevealFaultStatus {
				t.Fatalf("height %d expected deadline fault, got %v", tc.height, err)
			}
		} else if err != nil {
			t.Fatalf("last usable reveal height: %v", err)
		}
	}
	// A forged deadline preimage cannot turn an unavailable opening into a fault.
	bad := pending
	item := readItem[PendingKeyRecord](&bad.Tree, PendingKeyNamespace, 1)
	item.ExpiresAtH--
	if err := storeItem(&bad.Tree, PendingKeyNamespace, 1, &item); err != nil {
		t.Fatal(err)
	}
	ctx.Parent = &bad
	if err := ctx.ApplyFinalizedKeyReveals([]protocol.KeyRevealCommitment{reveal}, nil); err == nil || errors.Is(err, ErrInvalidKeyReveal) {
		t.Fatalf("inconsistent deadline was attributed to the candidate: %v", err)
	}

	overflow := initial
	ctx = keyRequestContext(&initial)
	ctx.Height = ^uint64(0) - 2
	outcomes, err = overflow.consumeRequests(ctx, []protocol.HubRequest{request})
	if err != nil || !slices.Equal(outcomes.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeReject}}) {
		t.Fatalf("overflowing admission did not refund: %+v, %v", outcomes, err)
	}
	assertKeyRequestStatus(t, &overflow, 1, Rejected)
	assertPendingKeyCount(t, &overflow, 0)
}

func TestKeyRevealTimeoutParameter(t *testing.T) {
	for _, tc := range []struct {
		values   [5]uint64
		accepted bool
	}{
		{[5]uint64{1}, false},
		{[5]uint64{2}, true},
		{[5]uint64{256}, true},
		{[5]uint64{MaxKeyRevealTimeout}, true},
		{[5]uint64{0}, false},
		{[5]uint64{MaxKeyRevealTimeout + 1}, false},
		{[5]uint64{1, 1}, false},
	} {
		s := BidState{KeyRevealTimeout: 8}
		want := s.KeyRevealTimeout
		if tc.accepted {
			want = tc.values[0]
		}
		if s.parameters(4, tc.values) != tc.accepted || s.KeyRevealTimeout != want {
			t.Fatalf("unexpected timeout transition for %v: %d", tc.values, s.KeyRevealTimeout)
		}
	}
}

// Four full prefixes expire on H257 through H260. No NORMAL runs between
// H256 and H260, so all 64 expiries precede the new prefix.
func TestConcentratedKeyExpiry(t *testing.T) {
	parent := newKeyRequestState(t)
	block := func(parent BidState, height uint64, reject bool) (BidState, EndBlockResolution) {
		t.Helper()
		c := keyRequestContext(&parent)
		c.Height = height
		next := parent.beginHeight()
		var prefix [16]protocol.HubRequest
		for i := range prefix {
			seq := parent.ConsumedSequence + 1 + uint64(i)
			r := keyRequest(seq, protocol.CreateSequencer, byte(seq+2))
			r.Applicant[1] = byte(seq)
			if reject {
				r.GweiAmount = 0
			}
			prefix[i] = r
		}
		resolution, err := next.consumeRequests(c, prefix[:])
		if err != nil {
			t.Fatal(err)
		}
		return next, resolution
	}
	for h := uint64(1); h <= 4; h++ {
		parent, _ = block(parent, h, false)
	}
	assertPendingKeyCount(t, &parent, 64)
	for _, reject := range []bool{false, true} {
		next, actions := block(parent, 260, reject)
		deposits, pending, action := 64, uint64(16), KeyRevealFeeAdmit
		if reject {
			deposits, pending, action = 80, 0, KeyRevealFeeReject
		}
		assertPendingKeyCount(t, &next, pending)
		if len(actions.KeyRevealFees) != 80 || len(actions.Deposits) != deposits {
			t.Fatalf("reject %v: %d fee and %d bond resolutions", reject, len(actions.KeyRevealFees), len(actions.Deposits))
		}
		for i, fee := range actions.KeyRevealFees {
			seq := uint64(i + 1)
			want := action
			status, reason := PendingKey, NoRejection
			if i < 64 {
				want = KeyRevealFeeRefundTip
				status = Expired
			} else if reject {
				status, reason = Rejected, BondBelowMinimum
			}
			r, ok := next.Request(seq)
			if !ok || r.Status != status || r.RejectionReason != reason || fee.Sequence != seq || fee.Action != want {
				t.Fatalf("sequence %d: request %+v, fee %+v", seq, r, fee)
			}
			raw, err := protocol.MarshalSSZ(&r)
			if err != nil || len(raw) != 155 || raw[154] != byte(reason) {
				t.Fatalf("invalid disposition at %d: %v", seq, err)
			}
			if i < deposits && (actions.Deposits[i].Request.Sequence != seq || actions.Deposits[i].Accepted) {
				t.Fatalf("wrong bond disposition at %d", seq)
			}
		}
	}
}

func TestPenaltyAccounting(t *testing.T) {
	for _, tc := range []struct{ bond, rate, want uint64 }{
		{1001, 0, 0}, {1001, 1, 1}, {1001, 50, 6}, {1001, 10000, 1001},
		{^uint64(0), 50, 92233720368547759},
	} {
		s := newKeyRequestState(t)
		s.SlashBPS = tc.rate
		s.JailSeconds = 10
		m := s.Members[1]
		m.Bond = Bond{ActiveGwei: tc.bond, BidBalanceGwei: 100, PendingGwei: 7}
		s.Custody = Custody{BondGwei: tc.bond, BidBalanceGwei: 100, UnpaidPrincipalGwei: 7}
		s.Members[1] = m
		if err := s.RestoreCommitments(); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []protocol.CommitResult{protocol.NoReveal, protocol.InvalidPayload} {
			next, err := s.ApplyDiscipline(1, 100, 42, kind)
			if err != nil {
				t.Fatal(err)
			}
			member := next.Members[1]
			slash, jail := tc.want, uint64(0)
			if kind == protocol.NoReveal {
				slash, jail = 0, 52
			}
			want := Custody{BondGwei: tc.bond - slash, UnpaidPrincipalGwei: 7, PendingPenaltyGwei: 100 + slash}
			if next.Custody != want || member.ActiveGwei != want.BondGwei || member.BidBalanceGwei != 0 || member.PendingGwei != 7 || member.JailUntil != jail || member.SlashRestricted != (kind == protocol.InvalidPayload) {
				t.Fatalf("%+v kind %d: %+v %+v", tc, kind, next.Custody, member)
			}
		}
	}
	if ValidAuction(100000, 1, 10001, 200000, 0) {
		t.Fatal("slash exceeds active bond")
	}
}
