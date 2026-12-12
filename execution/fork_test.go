package execution

import (
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// Observe the code actually installed at each release-cursor write.
type hubReleaseWrite struct{ from, to, code common.Hash }
type observedHubState struct {
	*state.StateDB
	writes []hubReleaseWrite
}

func (s *observedHubState) SetState(addr common.Address, key, value common.Hash) common.Hash {
	old := s.StateDB.SetState(addr, key, value)
	if key == hubReleaseSlot {
		s.writes = append(s.writes, hubReleaseWrite{old, value, s.GetCodeHash(addr)})
	}
	return old
}

func TestHubForkPredecessor(t *testing.T) {
	f := HubForks{Heights: [2]uint64{2, 3}}
	for i := range f.Releases {
		code := []byte{0x60, byte(i), 0x00}
		f.Releases[i] = HubRelease{code, crypto.Keccak256Hash(code)}
	}
	hub := common.Address{1}
	for _, tc := range []struct {
		name        string
		stage, code byte
		layout      common.Hash
		badRelease  int
		reason      string
	}{
		{"wrong code", 0, 1, oldHubLayoutID, 0, "hub predecessor code hash mismatch"},
		{"skipped", 1, 0, HubLayoutID, 0, "hub predecessor release position mismatch"},
		{"already applied", 2, 2, HubLayoutID, 0, "hub predecessor release position mismatch"},
		{"wrong layout", 0, 0, common.Hash{}, 0, "hub predecessor layout mismatch"},
		{"wrong intermediate", 0, 0, oldHubLayoutID, 1, "unapproved Hub successor code"},
		{"wrong final", 0, 0, oldHubLayoutID, 2, "unapproved Hub successor code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
			if err != nil {
				t.Fatal(err)
			}
			db.SetState(hub, hubLayoutSlot, tc.layout)
			db.SetState(hub, hubReleaseSlot, common.BytesToHash([]byte{tc.stage}))
			db.SetCode(hub, f.Releases[tc.code].Code, tracing.CodeChangeGenesis)
			plan := f
			if tc.badRelease != 0 {
				plan.Releases[tc.badRelease].Hash = common.Hash{}
			}
			if err = plan.apply(db.Copy(), hub, 1, 4); err == nil || err.Error() != tc.reason {
				t.Fatalf("release chain: %v, want %q", err, tc.reason)
			}
		})
	}
	base, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		t.Fatal(err)
	}
	base.SetState(hub, hubLayoutSlot, oldHubLayoutID)
	base.SetCode(hub, f.Releases[0].Code, tracing.CodeChangeGenesis)
	db := &observedHubState{StateDB: base.Copy()}
	if err := f.apply(db, hub, 1, 4); err != nil {
		t.Fatal(err)
	}
	one, two := common.BytesToHash([]byte{1}), common.BytesToHash([]byte{2})
	want := []hubReleaseWrite{{common.Hash{}, one, f.Releases[1].Hash}, {one, two, f.Releases[2].Hash}}
	if !slices.Equal(db.writes, want) || db.GetState(hub, hubLayoutSlot) != HubLayoutID {
		t.Fatalf("release writes: %v", db.writes)
	}
	db.writes = nil
	if err := f.apply(db, hub, 4, 5); err != nil || len(db.writes) != 0 {
		t.Fatal("repeated installed upgrade", err)
	}
	// Keep the cumulative code size legal while testing schedule ordering.
	f.Heights = [2]uint64{3, 2}
	if err := f.Validate(); err == nil || err.Error() != "unordered Hub upgrades" {
		t.Fatal("unordered heights", err)
	}
	f.Heights = [2]uint64{2, 3}
	f.Releases[2].Code = make([]byte, MaxForkCodeBytes-len(f.Releases[1].Code))
	if err := f.Validate(); err != nil {
		t.Fatalf("rejected exact cumulative code budget: %v", err)
	}
	f.Releases[2].Code = append(f.Releases[2].Code, 0)
	if err := f.Validate(); err == nil || err.Error() != "hub upgrade combination exceeds code budget" {
		t.Fatal("cumulative code budget", err)
	}
}
