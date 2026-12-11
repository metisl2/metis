package state

import (
	"encoding/binary"
	"errors"
	"maps"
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
		KeyRevealTimeout: 256,
		ValidatorKey:     protocol.KeyRecord{Algorithm: 1, KeyID: [32]byte{1}},
		Tree:             *New(keyRequestNetwork),
		Members: map[uint64]Member{
			1: {Key: protocol.KeyRecord{Algorithm: 1, KeyID: [32]byte{2}}, Owner: Address(requestOwner), Permission: true},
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
	r := protocol.HubRequest{Schema: protocol.RequestSchema, Instance: keyRequestNetwork, Sequence: sequence, Kind: kind,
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

func cancelRequest(sequence, target uint64, caller common.Address, admin uint64) protocol.HubRequest {
	r := keyRequest(sequence, protocol.CancelKeyRequest, 0)
	r.Applicant, r.Values = caller, [5]uint64{target, admin}
	return r
}

func keyRequestContext(parent *BidState) RequestContext {
	return RequestContext{Instance: keyRequestNetwork, Height: parent.ConsumedSequence + 1, Hub: protocol.RequestHubAddress(), Parent: parent,
		SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Profile)}
}

func consumeKeyRequestBlock(t *testing.T, parent BidState, reveals []protocol.KeyRevealCommitment, requests ...protocol.HubRequest) (BidState, EndBlockResolution) {
	t.Helper()
	ctx := keyRequestContext(&parent)
	if err := ctx.ApplyFinalizedKeyReveals(reveals, nil); err != nil {
		t.Fatal(err)
	}
	next := parent
	next.Members = maps.Clone(parent.Members)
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
	next, outcomes := consumeKeyRequestBlock(t, pending, reveals, cancelRequest(10, 1, requestOwner, 0))
	assertKeyRequestStatus(t, &next, 1, Accepted)
	assertKeyRequestStatus(t, &next, 6, Rejected)
	assertKeyRequestStatus(t, &next, 7, Accepted)
	assertKeyRequestStatus(t, &next, 10, Rejected)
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

func TestPendingKeyCancellationPermissions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      protocol.RequestKind
		caller    common.Address
		admin     uint64
		cancelled bool
	}{
		{"creation applicant", protocol.CreateSequencer, requestOwner, 0, true},
		{"creation administrator", protocol.CreateSequencer, requestAdmin, 1, true},
		{"creation outsider", protocol.CreateSequencer, requestAdmin, 0, false},
		{"rotation applicant", protocol.SetSequencerKey, requestOwner, 0, true},
		{"rotation administrator lacks authorization", protocol.SetSequencerKey, requestAdmin, 1, false},
		{"validator applicant lacks current authorization", protocol.AppointValidator, requestAdmin, 0, false},
		{"validator authorized successor", protocol.AppointValidator, common.Address{4}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending, _ := consumeKeyRequestBlock(t, newKeyRequestState(t), nil, keyRequest(1, tc.kind, 3))
			next, resolution := consumeKeyRequestBlock(t, pending, nil, cancelRequest(2, 1, tc.caller, tc.admin), cancelRequest(3, 1, tc.caller, tc.admin))
			assertKeyRequestStatus(t, &next, 3, Rejected)
			if !tc.cancelled {
				assertKeyRequestStatus(t, &next, 1, PendingKey)
				assertKeyRequestStatus(t, &next, 2, Rejected)
				assertPendingKeyCount(t, &next, 1)
				if len(resolution.KeyRevealFees)+len(resolution.Deposits) != 0 {
					t.Fatalf("unauthorized cancellation resolved funds: %+v", resolution)
				}
				return
			}
			assertKeyRequestStatus(t, &next, 1, Cancelled)
			assertKeyRequestStatus(t, &next, 2, Accepted)
			assertPendingKeyCount(t, &next, 0)
			if !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeRefundTip}}) {
				t.Fatalf("cancellation fee resolutions %+v", resolution.KeyRevealFees)
			}
			if tc.kind == protocol.CreateSequencer && (len(resolution.Deposits) != 1 || resolution.Deposits[0].Accepted) {
				t.Fatalf("cancelled creation bond %+v", resolution.Deposits)
			}
			ctx := keyRequestContext(&next)
			err := ctx.ApplyFinalizedKeyReveals([]protocol.KeyRevealCommitment{{Sequence: 1, Algorithm: 1, KeyID: [32]byte{3}}}, nil)
			var fault *KeyRevealFault
			if !errors.As(err, &fault) || fault.Locator.Stage != protocol.KeyRevealFaultStatus {
				t.Fatalf("revealing after cancellation returned %v", err)
			}
		})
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
	member.ActiveGwei, member.EverQualified = 15, true
	initial.Members[1] = member
	initial.Custody.BondGwei, initial.MinBond, initial.SlashGwei = 15, 10, 7
	if err := initial.RestoreCommitments(); err != nil {
		t.Fatal(err)
	}
	revoke := keyRequest(2, protocol.RevokeSequencer, 0)
	revoke.Entity, revoke.Applicant = 1, requestAdmin
	pending, resolution := consumeKeyRequestBlock(t, initial, nil, keyRequest(1, protocol.SetSequencerKey, 3), revoke)
	if pending.Members[1].Permission || !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{1, KeyRevealFeeAdmit}}) {
		t.Fatal("revocation did not preserve the pending rotation")
	}
	for _, kind := range []protocol.CommitResult{protocol.NoReveal, protocol.InvalidPayload} {
		next, err := pending.ApplyDiscipline(1, 10, kind)
		if err != nil {
			t.Fatal(err)
		}
		if kind == protocol.InvalidPayload && !next.Members[1].Exiting {
			t.Fatal("test did not slash the member below MinBond")
		}
		assertKeyRequestStatus(t, &next, 1, PendingKey)
		assertPendingKeyCount(t, &next, 1)
		if sequence, err := next.PendingRotationBySequencer(1); sequence != 1 || err != nil {
			t.Fatalf("discipline outcome %v changed pending index: %d, %v", kind, sequence, err)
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
	cancelled := setback - 1
	replacement := setback + 2
	pending, resolution := consumeKeyRequestBlock(t, pending, nil, makeCreation(setback), cancelRequest(setback+1, cancelled, requestAdmin, 1), makeCreation(replacement))
	assertKeyRequestStatus(t, &pending, setback, Rejected)
	assertKeyRequestStatus(t, &pending, cancelled, Cancelled)
	assertKeyRequestStatus(t, &pending, replacement, PendingKey)
	assertPendingKeyCount(t, &pending, MaxPendingKeyRequests)
	if !slices.Equal(resolution.KeyRevealFees, []KeyRevealFeeResolution{{setback, KeyRevealFeeReject}, {cancelled, KeyRevealFeeRefundTip}, {replacement, KeyRevealFeeAdmit}}) {
		t.Fatalf("capacity/cancellation resolutions %+v", resolution)
	}
	if !slices.Equal(resolution.Deposits, []protocol.DepositResolution{{Request: makeCreation(setback)}, {Request: makeCreation(cancelled)}}) {
		t.Fatalf("capacity/cancellation bond resolutions %+v", resolution.Deposits)
	}
	var reveals [protocol.MaxKeyRevealsPerCandidate]protocol.KeyRevealCommitment
	var requests [protocol.MaxRequestPrefix]protocol.HubRequest
	var want []KeyRevealFeeResolution
	for i := range reveals {
		sequence := uint64(i) + 1
		if sequence == cancelled {
			sequence = replacement
		}
		r := makeCreation(sequence)
		reveals[i] = protocol.KeyRevealCommitment{Sequence: r.Sequence, Algorithm: 1, KeyID: r.KeyID}
		want = append(want, KeyRevealFeeResolution{r.Sequence, KeyRevealFeeSettle})
	}
	for i := range requests {
		requests[i] = makeCreation(pending.ConsumedSequence + uint64(i) + 1)
		want = append(want, KeyRevealFeeResolution{requests[i].Sequence, KeyRevealFeeReject})
	}
	next, resolution := consumeKeyRequestBlock(t, pending, reveals[:], requests[:]...)
	if len(resolution.KeyRevealFees) != MaxKeyRevealFeeResolutions || !slices.Equal(resolution.KeyRevealFees, want) || len(resolution.Deposits) != MaxKeyRevealFeeResolutions {
		t.Fatalf("resolutions of mixed prefix %+v", resolution)
	}
	assertPendingKeyCount(t, &next, MaxPendingKeyRequests-protocol.MaxKeyRevealsPerCandidate)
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
			count := uint64(17)
			return storeLedgerValue(tree, PendingKeyCountNamespace, nil, &count)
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
		{[5]uint64{1}, true},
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
