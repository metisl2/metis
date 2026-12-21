package da

// PackTotalAndGroupIndex binds a Compact call to the Batch size and group.
func PackTotalAndGroupIndex(total, groupIndex uint32) (uint64, error) {
	if _, _, err := GroupBounds(int(total), int(groupIndex)); err != nil {
		return 0, err
	}
	return uint64(total)<<32 | uint64(groupIndex), nil
}
