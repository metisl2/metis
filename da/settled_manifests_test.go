package da

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestSettledManifests(t *testing.T) {
	instance := common.Hash{1}
	a := BatchManifest{NetworkInstanceID: instance, DACodecVersion: DevelopmentCodecVersion, StartHeight: 1, EndHeight: 2, ParentBlockID: common.Hash{2}, LastBlockID: common.Hash{3}}
	b := BatchManifest{NetworkInstanceID: instance, DACodecVersion: DevelopmentCodecVersion, StartHeight: 3, EndHeight: 3, ParentBlockID: a.LastBlockID, LastBlockID: common.Hash{4}}
	c := BatchManifest{NetworkInstanceID: instance, DACodecVersion: DevelopmentCodecVersion, StartHeight: 4, EndHeight: 6, ParentBlockID: b.LastBlockID, LastBlockID: common.Hash{5}}
	ids := make([]common.Hash, 3)
	for i, m := range []BatchManifest{a, b, c} {
		id, err := m.ID()
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}

	// The ID is the contract's commitment to the Batch IDs, for one Batch too.
	alone, _ := BatchCommitment(ids[:1])
	if id, err := (SettledManifests{a}).ID(); err != nil || id != alone || id == ids[0] {
		t.Fatal("single manifest", id, err)
	}
	all := SettledManifests{a, b, c}
	id, err := all.ID()
	if want, _ := BatchCommitment(ids); err != nil || id != want {
		t.Fatal("three manifests", id, err)
	}
	if other, _ := (SettledManifests{a, c, b}).ID(); other == id {
		t.Fatal("commitment ignores the order")
	}
	if err := all.Check(); err != nil || all.First() != a || all.Last() != c {
		t.Fatal(err)
	}
	if _, err := (SettledManifests{}).ID(); err == nil {
		t.Fatal("commitment to no Batch")
	}

	gap, fork, foreign, codec, empty := c, b, b, b, a
	gap.StartHeight = 5
	fork.ParentBlockID = common.Hash{9}
	foreign.NetworkInstanceID = common.Hash{9}
	codec.DACodecVersion++
	empty.StartHeight = 0
	for name, s := range map[string]SettledManifests{
		"none": nil, "reversed": {b, a}, "repeated": {a, a}, "gap": {a, b, gap}, "another parent": {a, fork},
		"another network": {a, foreign}, "another codec": {a, codec}, "height zero": {empty},
	} {
		if s.Check() == nil {
			t.Fatal("accepted:", name)
		}
	}

	raw, err := all.ABIEncode()
	if err != nil || len(raw) != 3*ManifestABIBytes {
		t.Fatal(len(raw), err)
	}
	decoded, err := DecodeSettledManifests(raw)
	if err != nil || !decoded.Equal(all) {
		t.Fatal("round trip", err)
	}
	single, err := a.ABIEncode()
	if err != nil {
		t.Fatal(err)
	}
	if one, err := DecodeSettledManifests(single); err != nil || !one.Equal(SettledManifests{a}) {
		t.Fatal("one manifest keeps its encoding", err)
	}
	for name, bad := range map[string][]byte{"empty": nil, "truncated": raw[:len(raw)-1], "trailing": append(append([]byte{}, raw...), 0)} {
		if _, err := DecodeSettledManifests(bad); err == nil {
			t.Fatal("decoded:", name)
		}
	}
	// Whole manifests that do not continue each other.
	if _, err := DecodeSettledManifests(append(append([]byte{}, raw[ManifestABIBytes:2*ManifestABIBytes]...), raw[:ManifestABIBytes]...)); err == nil {
		t.Fatal("decoded manifests out of order")
	}
}
