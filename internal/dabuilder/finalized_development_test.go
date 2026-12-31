//go:build metis_dev_recovery

package dabuilder

import "testing"

func TestFinalizedPreparedReuse(t *testing.T) {
	testFinalizedPreparedReuse(t, true)
}
