package state

import (
	"testing"

	"github.com/metisl2/metis/protocol"
)

func TestDelayedTopUpUsesEnqueueHeight(t *testing.T) {
	for _, tc := range []struct {
		height uint64
		want   bool
	}{{3, false}, {4, false}, {5, true}} {
		m := Member{CreationHeight: 4, ActiveGwei: 10}
		parent := BidState{Members: map[uint64]Member{3: m}}
		next := BidState{Tree: *New(protocol.NetworkInstanceID{}), Members: map[uint64]Member{3: m}}
		next.Custody.BondGwei = m.ActiveGwei
		r := protocol.HubRequest{Kind: protocol.TopUp, Entity: 3, GweiAmount: 2, EnqueuedHeight: tc.height}
		ok, err := next.applyRequest(RequestContext{Parent: &parent, Height: 6}, r, &RequestRecord{}, false, protocol.NativePublicKey{})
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
		if got != tc.want || !got && s.NativeConfig != prior || got && (s.FixedReward != 1 || s.JailSeconds != tc.jail || s.Delay != tc.delay) {
			t.Errorf("duration update jail=%d delay=%d accepted=%t config=%+v", tc.jail, tc.delay, got, s.NativeConfig)
		}
	}
}

// Keep the slash restriction present so only the exit state can block restoration.
func TestRestoreSequencerDuringExit(t *testing.T) {
	for _, exiting := range []bool{false, true} {
		m := Member{SlashRestricted: true, Exiting: exiting, ActiveGwei: 10}
		parent := BidState{Members: map[uint64]Member{1: m}}
		next := BidState{Tree: *New(protocol.NetworkInstanceID{}), Members: map[uint64]Member{1: m}}
		ok, err := next.applyRequest(RequestContext{Parent: &parent}, protocol.HubRequest{Kind: protocol.RestoreSequencer, Entity: 1}, &RequestRecord{}, false, protocol.NativePublicKey{})
		got := next.Members[1]
		if err != nil || ok == exiting || got.SlashRestricted != exiting || got.Exiting != exiting {
			t.Fatalf("exiting=%t restored=%t discipline=%+v error=%v", exiting, ok, got.Discipline, err)
		}
	}
}
