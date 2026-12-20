package state

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strconv"
	"testing"

	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
)

func TestKeyRevealPolicyClassification(t *testing.T) {
	network := protocol.NetworkInstanceID{1}
	state := BidState{Schedule: testkeys.Schedule, Tree: *New(network), KeyRevealTimeout: 256}
	if err := state.storePendingKeySequences(PendingKeySequences{}, 0); err != nil {
		t.Fatal(err)
	}
	reveal := protocol.KeyRevealCommitment{Sequence: 1, Algorithm: 2, KeyID: protocol.ConsensusKeyID(network, 2, []byte{3})}
	request := protocol.HubRequest{EnqueuedExecutionTime: 1, Instance: network, Sequence: reveal.Sequence, Kind: protocol.AppointValidator, EnqueuedHeight: 1,
		KeyID: reveal.KeyID, Recipient: [20]byte{1}}
	ctx := RequestContext{Instance: network, Height: 1, Parent: &state, SignaturePolicy: protocol.SignaturePolicyFor(testkeys.Version)}
	if _, err := state.consumeRequest(ctx, request, false, new(EndBlockResolution)); err != nil {
		t.Fatal(err)
	}
	ctx.Height = 2
	if err := ctx.AuthenticateKeyRevealCommitments([]protocol.KeyRevealCommitment{reveal}, nil); !errors.Is(err, ErrInvalidKeyReveal) || !errors.Is(err, protocol.ErrUnsupportedSignatureAlgorithm) {
		t.Fatalf("pending request for an unapproved algorithm: %v", err)
	}
	ctx.SignaturePolicy = protocol.SignaturePolicyFor(0)
	if err := ctx.AuthenticateKeyRevealCommitments([]protocol.KeyRevealCommitment{reveal}, nil); !errors.Is(err, protocol.ErrUnknownProtocolVersion) || errors.Is(err, ErrInvalidKeyReveal) {
		t.Fatalf("unknown protocol version: %v", err)
	}
}

func TestDelayedTopUpUsesEnqueueHeight(t *testing.T) {
	for _, tc := range []struct {
		height uint64
		want   bool
	}{{3, false}, {4, false}, {5, true}} {
		m := Member{Owner: Address(requestOwner), CreationHeight: 4, ActiveGwei: 10}
		parent := BidState{HasSequencerIndex: true, LastSequencerIndex: 3, Members: map[uint64]Member{3: m}}
		next := BidState{HasSequencerIndex: true, LastSequencerIndex: 3, Tree: *New(protocol.NetworkInstanceID{}), Members: map[uint64]Member{3: m}}
		next.Custody.BondGwei = m.ActiveGwei
		r := protocol.HubRequest{Applicant: requestOwner, Recipient: requestOwner, Kind: protocol.TopUp, Entity: 3, GweiAmount: 2, EnqueuedHeight: tc.height}
		ok, err := next.applyRequest(RequestContext{Parent: &parent, Height: 6}, r, &RequestRecord{}, false, protocol.KeyRecord{})
		wantBalance := m.ActiveGwei
		if tc.want {
			wantBalance += r.GweiAmount
		}
		if err != nil || ok != tc.want || next.Members[3].ActiveGwei != wantBalance || next.Custody.BondGwei != wantBalance {
			t.Errorf("enqueued H=%d: accepted=%t bond=%d custody=%d err=%v", tc.height, ok, next.Members[3].ActiveGwei, next.Custody.BondGwei, err)
		}
	}
}

func TestDurationParameterBounds(t *testing.T) {
	for _, tc := range []struct {
		jail, delay uint64
		want        bool
	}{
		{MaxDurationSeconds, MaxDurationSeconds, true},
		{MaxDurationSeconds + 1, 0, false},
		{0, MaxDurationSeconds + 1, false},
	} {
		s := BidState{FixedReward: 2, JailSeconds: 3, Delay: 4}
		prior := s.NativeConfig
		got := s.parameters(3, [5]uint64{1, tc.jail, tc.delay})
		if got != tc.want || !got && !reflect.DeepEqual(s.NativeConfig, prior) || got && (s.FixedReward != 1 || s.JailSeconds != tc.jail || s.Delay != tc.delay) {
			t.Errorf("duration update jail=%d delay=%d accepted=%t config=%+v", tc.jail, tc.delay, got, s.NativeConfig)
		}
	}
}

// Keep the slash restriction present so only the exit state can block restoration.
func TestRestoreSequencerDuringExit(t *testing.T) {
	for _, exiting := range []bool{false, true} {
		m := Member{SlashRestricted: true, Exiting: exiting, ActiveGwei: 10}
		parent := BidState{Registered: []uint64{1}, HasSequencerIndex: true, LastSequencerIndex: 1, Members: map[uint64]Member{1: m}}
		next := BidState{Registered: []uint64{1}, HasSequencerIndex: true, LastSequencerIndex: 1, Tree: *New(protocol.NetworkInstanceID{}), Members: map[uint64]Member{1: m}}
		ok, err := next.applyRequest(RequestContext{Parent: &parent}, protocol.HubRequest{EnqueuedHeight: 1, Kind: protocol.RestoreSequencer, Entity: 1}, &RequestRecord{}, false, protocol.KeyRecord{})
		got := next.Members[1]
		if err != nil || ok == exiting || got.SlashRestricted != exiting || got.Exiting != exiting {
			t.Fatalf("exiting=%t restored=%t discipline=%+v error=%v", exiting, ok, got.Discipline, err)
		}
	}
}

func TestExecutionParameterUpdates(t *testing.T) {
	var rows []struct {
		Values   [5]string
		Accepted bool
		Expected [3]string
	}
	raw, err := os.ReadFile("../spec/testvectors/execution-parameters/parameter-updates.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	s := newKeyRequestState(t)
	for i, row := range rows {
		var values [5]uint64
		for j, v := range row.Values {
			values[j], err = strconv.ParseUint(v, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
		}
		got := s.parameters(5, values)
		p := s.Execution
		if got != row.Accepted || [3]string{strconv.FormatUint(p.TargetGasLimit, 10), strconv.FormatUint(p.MaxTransactions, 10), strconv.FormatUint(p.MaxCandidateBytes, 10)} != row.Expected {
			t.Fatalf("update %d: %+v %t", i, p, got)
		}
	}
}
