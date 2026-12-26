package genesis

import (
	"bytes"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func TestPublishedOpeningAndAnchor(t *testing.T) {
	i := approvedFixture(t)
	s, err := i.BidState()
	if err != nil {
		t.Fatal(err)
	}
	network, root, published := i.NetworkInstanceID(), i.Commitments.ConsensusStateRoot, i.GenesisAnchorRoot()
	opening, err := PublishedProof(&s.Tree, network, published)
	if err != nil {
		t.Fatal(err)
	}
	if err = opening.Verify(network, root); err != nil {
		t.Fatal(err)
	}
	if len(opening.Proof) <= 32 {
		t.Fatal("expected nondefault siblings")
	}
	altered := func(a common.Hash) common.Hash { a[0] ^= 1; return a }
	if opening.Verify(altered(network), root) == nil || opening.Verify(network, altered(root)) == nil {
		t.Fatal("substituted network or CL root")
	}
	if err = state.VerifyTypedProof(protocol.NetworkInstanceID(network), state.ConsensusStateRoot(root), sourceAnchor, []byte{0}, protocol.Hash(published), opening.Proof); err == nil {
		t.Fatal("wrong leaf key")
	}
	if _, err := PublishedProof(&s.Tree, network, altered(published)); err == nil {
		t.Fatal("substituted Published leaf")
	}
	for _, pos := range []int{0, 31, 32, len(opening.Proof) - 1} {
		o := opening
		o.Proof = bytes.Clone(opening.Proof)
		o.Proof[pos] ^= 1
		if o.Verify(network, root) == nil {
			t.Fatalf("altered proof at byte %d", pos)
		}
	}
	for _, proof := range [][]byte{nil, opening.Proof[:31], opening.Proof[:len(opening.Proof)-1], append(bytes.Clone(opening.Proof), 0)} {
		if (PublishedOpening{published, proof}).Verify(network, root) == nil {
			t.Fatal("invalid helper count accepted")
		}
	}
	raw, err := i.AnchorBytes(i.Anchor())
	if err != nil || len(raw) != 252 {
		t.Fatal("Anchor SSZ", err)
	}
	recovered, err := i.PublishedAnchor(raw, published)
	if err != nil || recovered.Observation != (common.Hash{}) {
		t.Fatal("unexpected native observation", err)
	}
	roundTrip, err := i.AnchorBytes(recovered)
	if err != nil || !bytes.Equal(roundTrip, raw) {
		t.Fatal("lost committed fields", err)
	}
	if _, err = i.PublishedAnchor(raw, altered(published)); err == nil {
		t.Fatal("different Plan")
	}
	for _, bad := range [][]byte{raw[:251], append(bytes.Clone(raw), 0)} {
		if _, err = i.PublishedAnchor(bad, published); err == nil {
			t.Fatal("noncanonical Anchor extent")
		}
	}
	// Recommit each mutation so rejection cannot depend on an old root.
	for _, pos := range []int{8, 80, 248} {
		other := bytes.Clone(raw)
		other[pos] ^= 1
		plan, err := AnchorInputRoot(other)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = i.PublishedAnchor(other, plan); err == nil {
			t.Fatalf("invalid slot, authority or fork at %d", pos)
		}
	}
}
