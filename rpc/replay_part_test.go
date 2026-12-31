package rpc

import (
	"testing"

	"github.com/metisl2/metis/storage"
)

// A part is read from a single stored row, so its size divides the segment's.
func TestReplayWitnessPartDividesSegment(t *testing.T) {
	if storage.WitnessSegmentBytes%replayWitnessPartBytes != 0 {
		t.Fatalf("part of %d bytes does not divide the segment of %d", replayWitnessPartBytes, storage.WitnessSegmentBytes)
	}
}
