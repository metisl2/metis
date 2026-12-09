package l1sync

import (
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/da"
)

func TestPublicationEvidenceUsesPositionsBeforeAcceptance(t *testing.T) {
	hashes := []common.Hash{{1, 4}, {1, 4}, {1, 5}}
	b := batch{id: common.Hash{1}, manifest: da.BatchManifest{EncodedLength: 2*da.BlobCapacity + 1, BlobHashesRoot: da.BlobHashRoot(hashes)}}
	entry := publicationRange{
		Register: types.Log{BlockNumber: 2, TxIndex: 1, Index: 3},
		Accept:   types.Log{BlockNumber: 2, TxIndex: 2, Index: 6},
	}
	carriers := make(map[l1Event]publicationCarrier)
	build := func(offset uint32, index, tx uint, part []common.Hash) types.Log {
		t.Helper()
		data, err := publicationLogArgs.Pack(offset, uint32(len(part)))
		if err != nil {
			t.Fatal(err)
		}
		log := types.Log{BlockNumber: 2, TxIndex: tx, Index: index, TxHash: common.Hash{byte(tx)}, Data: data, Topics: []common.Hash{daPublished, b.id}}
		carriers[eventPoint(log)] = publicationCarrier{part, BeaconBlobLocation{8, int(index)}}
		return log
	}
	first := build(1, 4, 1, hashes[1:])
	second := build(0, 5, 2, hashes[:2])
	duplicate := build(0, 4, 2, hashes[:2])
	tooEarly := build(0, 2, 1, hashes)
	tooLate := build(0, 7, 2, hashes)
	var err error
	entry.Blobs, err = b.selectPublications(entry.Register, entry.Accept, []types.Log{tooEarly, second, first, duplicate, tooLate})
	if err != nil {
		t.Fatal(err)
	}
	got, locations, err := b.verifyPublicationCoverage(entry, carriers)
	if err != nil || !slices.Equal(got, hashes) {
		t.Fatalf("overlapping publication coverage: %v, %v", got, err)
	}
	if len(locations[0]) != 2 || len(locations[1]) != 3 || len(locations[2]) != 1 {
		t.Fatalf("recovery lost repeated carriers: %v", locations)
	}
	if _, err := b.selectPublications(entry.Register, entry.Accept, []types.Log{first, tooLate}); err == nil {
		t.Fatal("post-acceptance coverage was accepted")
	}
	for _, part := range [][]common.Hash{nil, {{1, 9}, hashes[2]}, {hashes[1], {1, 9}}} {
		carriers[eventPoint(first)] = publicationCarrier{Hashes: part}
		if _, _, err := b.verifyPublicationCoverage(entry, carriers); err == nil {
			t.Fatalf("substituted carrier was accepted: %v", part)
		}
	}
}
