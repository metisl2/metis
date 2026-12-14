package state

import (
	"encoding/hex"
	"testing"

	"github.com/metisl2/metis/protocol"
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func unhex(t testing.TB, s string) []byte {
	t.Helper()
	v, err := hex.DecodeString(s)
	must(t, err)
	return v
}
func equalHex(t *testing.T, got []byte, want string) {
	t.Helper()
	if hex.EncodeToString(got) != want {
		t.Fatalf("got %x, want %s", got, want)
	}
}
func TestFrontierCanonicalBounds(t *testing.T) {
	full := New(protocol.NetworkInstanceID{1})
	// Two paths diverging at the final bit give 255 opaque sibling bits.
	var left, right digest
	right[31] = 1
	parent := full.Root()
	proof := func() Frontier { return full.frontier(accessSet{left: {}, right: {}}) }
	if _, err := OpenFrontier(full.network, parent, proof()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		change     func(*Frontier)
	}{
		{"duplicate", "unordered native witness leaves", func(f *Frontier) { f.Leaves[1] = f.Leaves[0] }},
		{"unsorted", "unordered native witness leaves", func(f *Frontier) { f.Leaves[0], f.Leaves[1] = f.Leaves[1], f.Leaves[0] }},
		{"tail bit", "invalid native frontier", func(f *Frontier) { f.Bitmap[len(f.Bitmap)-1] |= 0x80 }},
		{"unused helper", "invalid native frontier", func(f *Frontier) { f.Helpers = append(f.Helpers, make([]byte, 32)...) }},
		{"leaf budget", "native frontier exceeds leaf budget", func(f *Frontier) { f.Leaves = make([]OpenedLeaf, 4097) }},
		{"preimage budget", "native frontier exceeds preimage budget", func(f *Frontier) { f.Leaves[0].Data = make([]byte, MaxOpenedValueBytes+1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := proof()
			tc.change(&f)
			if _, err := OpenFrontier(full.network, parent, f); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v want %s", err, tc.want)
			}
		})
	}
}

func TestAuthenticatedTypedState(t *testing.T) {
	full := New(protocol.NetworkInstanceID{1})
	for _, ns := range []uint16{0, 1, 2} {
		if _, err := full.PutTypedValue(ns, nil, digest{}); err == nil {
			t.Fatal(ns)
		}
	}
	must(t, storeItem(full, PaymentItemNamespace, 1, new(uint64(7))))
	root := full.Root()
	full.Track()
	readItem[uint64](full, PaymentItemNamespace, 1)
	readLedgerValue[uint64](full, PaymentItemNamespace, indexKey(2))
	f := full.frontier(full.access)
	if _, err := OpenFrontier(full.network, ConsensusStateRoot{}, f); err == nil {
		t.Fatal("wrong root")
	}
	partial, err := OpenFrontier(full.network, root, f)
	must(t, err)
	if readItem[uint64](&partial, PaymentItemNamespace, 1) != 7 {
		t.Fatal("wrong preimage")
	}
	if _, ok := readLedgerValue[uint64](&partial, PaymentItemNamespace, indexKey(2)); ok {
		t.Fatal("unexpected item")
	}
	for _, tree := range []*Tree{full, &partial} {
		must(t, storeItem(tree, PaymentItemNamespace, 2, new(uint64(9))))
	}
	if full.Root() != partial.Root() || root == full.Root() {
		t.Fatal("partial update")
	}
	if err := storeItem(&partial, PaymentItemNamespace, 3, new(uint64(1))); err == nil {
		t.Fatal("unopened write")
	}
}
