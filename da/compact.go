package da

// PackTotalAndOffset encodes the Batch size and first published position.
// The transaction supplies the number of published Blobs.
func PackTotalAndOffset(total, offset uint32) uint64 {
	return uint64(total)<<32 | uint64(offset)
}
