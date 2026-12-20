package da

import (
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
)

func TestSettledManifests(t *testing.T) {
	instance := common.Hash{1}
	a := BatchManifest{NetworkInstanceID: instance, DACodecVersion: DevelopmentCodecVersion, StartHeight: 1, EndHeight: 2, StartExecutionTime: 7, EndExecutionTime: 8, ParentBlockID: common.Hash{2}, LastBlockID: common.Hash{3}}
	b := BatchManifest{NetworkInstanceID: instance, DACodecVersion: DevelopmentCodecVersion, StartHeight: 3, EndHeight: 3, StartExecutionTime: 8, EndExecutionTime: 8, ParentBlockID: a.LastBlockID, LastBlockID: common.Hash{4}}
	c := BatchManifest{NetworkInstanceID: instance, DACodecVersion: DevelopmentCodecVersion, StartHeight: 4, EndHeight: 6, StartExecutionTime: 9, EndExecutionTime: 11, ParentBlockID: b.LastBlockID, LastBlockID: common.Hash{5}}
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
	zeroTime, twoTimes, backwards := a, b, c
	zeroTime.StartExecutionTime = 0
	twoTimes.EndExecutionTime++
	backwards.StartExecutionTime = b.EndExecutionTime - 1
	for name, s := range map[string]SettledManifests{
		"none": nil, "reversed": {b, a}, "repeated": {a, a}, "gap": {a, b, gap}, "another parent": {a, fork},
		"another network": {a, foreign}, "another codec": {a, codec}, "height zero": {empty},
		"time zero": {zeroTime}, "one height with different times": {twoTimes}, "time regression": {b, backwards},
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

func TestRangeCommitments(t *testing.T) {
	f, err := jsonfile.Read[struct {
		Vectors []struct {
			Batches, Replays, Bitmaps []common.Hash
			SettlementClaims
		}
	}]("../spec/testvectors/da/settlement-ranges.json")
	if err != nil || len(f.Vectors) != 3 {
		t.Fatal("missing settlement vectors", err)
	}
	for k, v := range f.Vectors {
		if len(v.Batches) != []int{1, 2, 64}[k] {
			t.Fatal("unexpected settlement size")
		}
		if got, ok := BatchCommitment(v.Batches); !ok || got != v.BatchCommitment || replayCommitment(v.Replays) != v.ReplayCommitment ||
			publicationCommitment(v.Range, v.Bitmaps) != v.RangePublicationCommitment {
			t.Fatal("range commitments", k, got)
		}
		bad := slices.Clone(v.Bitmaps)
		bad[0][31] ^= 1
		if publicationCommitment(v.Range, bad) == v.RangePublicationCommitment {
			t.Fatal("accepted partial publication")
		}
		span := v.Range
		span[23] ^= 1
		if publicationCommitment(span, v.Bitmaps) == v.RangePublicationCommitment {
			t.Fatal("accepted different execution time")
		}
	}
	if _, ok := BatchCommitment(append(slices.Clone(f.Vectors[2].Batches), common.Hash{8})); ok {
		t.Fatal("accepted 65 Batches")
	}
	if _, ok := BatchCommitment([]common.Hash{{8}, {8}}); ok {
		t.Fatal("accepted duplicate Batch")
	}
}

func TestSettlementHeightBudget(t *testing.T) {
	m := BatchManifest{DACodecVersion: 1, EncodedLength: MaxBatchBytes, StartHeight: 1, EndHeight: 1025, StartExecutionTime: 1, EndExecutionTime: 1025}
	if _, err := (SettledManifests{m}).Claims(v1Schedule); err != nil {
		t.Fatal("1024 is a standalone signature sync policy", err)
	}
	m.EndHeight = maxBatchHeights + 1
	if (SettledManifests{m}).Check() == nil {
		t.Fatal("accepted more heights than fit the expanded budget")
	}
}

func TestDAPublicationMask(t *testing.T) {
	for _, n := range []int{1, 2, 64, 65, 255, 256} {
		var want common.Hash
		for i := range n {
			want[31-i/8] |= 1 << uint(i%8)
		}
		for _, length := range []int{(n-1)*BlobCapacity + 1, n * BlobCapacity} {
			got, ok := (BatchManifest{EncodedLength: uint64(length)}).PublicationMask()
			if !ok || got != want {
				t.Fatal(length, got, want)
			}
		}
	}
	for _, length := range []uint64{0, MaxBatchBytes + 1} {
		if _, ok := (BatchManifest{EncodedLength: length}).PublicationMask(); ok {
			t.Fatal(length)
		}
	}
}
