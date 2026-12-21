package main

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
)

func publicationArgs(hashes []common.Hash, start, count int) (uint32, uint64, []common.Hash) {
	g := start / da.BlobsPerGroup
	offset, size, err := da.GroupBounds(len(hashes), g)
	ok(err == nil && offset == start && size == count, "incomplete group")
	return uint32(g), must(da.PackTotalAndGroupIndex(uint32(len(hashes)), uint32(g))), must(da.BlobGroupProof(hashes, g)) // #nosec G115 -- group and extent are bounded by the 256-Blob Batch limit.
}
func registrationData(raw []byte) []byte   { return raw }
func publicationEvent(start, _ int) []byte { return hash(int64(start / da.BlobsPerGroup)).Bytes() }
