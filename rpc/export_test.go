package rpc

// SetReplayWitnessPartBytes lets tests split small Witnesses into several parts.
func SetReplayWitnessPartBytes(size uint64) (restore func()) {
	old := replayWitnessPartBytes
	replayWitnessPartBytes = size
	return func() { replayWitnessPartBytes = old }
}
