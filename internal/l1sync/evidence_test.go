package l1sync

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/da"
)

func TestPublicationEvidenceRequiresAcceptedPartition(t *testing.T) {
	batchID, instance := common.Hash{1}, common.Hash{2}
	var r route
	r.Instance, r.Address = instance, common.Address{3}
	hashes := []common.Hash{{1, 4}, {1, 5}}
	b := batch{id: batchID, manifest: da.BatchManifest{EncodedLength: da.BlobCapacity + 1, BlobHashesCommitment: da.BlobHashCommitment(hashes)}}
	entry := publicationRange{Accept: types.Log{BlockNumber: 3}, Register: types.Log{BlockNumber: 1}}
	carriers := make(map[l1Event][]common.Hash)
	build := func(offset uint32, index uint, part []common.Hash) types.Log {
		t.Helper()
		data, err := publicationLogArgs.Pack(offset)
		if err != nil {
			t.Fatal(err)
		}
		id, err := da.PublicationID(instance, batchID, offset, part)
		if err != nil {
			t.Fatal(err)
		}
		log := types.Log{BlockNumber: 2, Index: index, Address: r.Address, Data: data, Topics: []common.Hash{daPublished, batchID, id}}
		carriers[eventPoint(log)] = part
		return log
	}
	first, second := build(0, 0, hashes[:1]), build(1, 1, hashes[1:])
	combined := build(0, 2, hashes)
	ids := []common.Hash{first.Topics[2], second.Topics[2]}
	var err error
	entry.Blobs, err = b.selectPublications(entry.Register, entry.Accept, []types.Log{combined, second, first}, ids)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.verifyPublicationCoverage(r, entry, ids, carriers); err != nil {
		t.Fatalf("accepted partition rejected: %v", err)
	}
	entry.Blobs = []types.Log{combined}
	if _, err := b.verifyPublicationCoverage(r, entry, ids, carriers); err == nil {
		t.Fatal("an alternate partition satisfied acceptance")
	}
	entry.Blobs = []types.Log{first, second}
	carriers[eventPoint(second)] = []common.Hash{{1, 9}}
	if _, err := b.verifyPublicationCoverage(r, entry, ids, carriers); err == nil || !strings.Contains(err.Error(), "invalid publication identity") {
		t.Fatalf("different transaction hashes were accepted: %v", err)
	}
	delete(carriers, eventPoint(second))
	if _, err := b.verifyPublicationCoverage(r, entry, ids, carriers); err == nil || !strings.Contains(err.Error(), "Blob 1") {
		t.Fatalf("unverified transaction hashes were accepted: %v", err)
	}
}
