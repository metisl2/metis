//go:build !metis_dev_recovery

package publication

import (
	"path/filepath"
	"testing"
)

func TestProductionIgnoresDevelopmentAuthority(t *testing.T) {
	t.Setenv("METIS_RECOVERY_APPROVAL", filepath.Join(t.TempDir(), "must-not-be-read"))
	if got, err := recoveryApproval(testRoute()); err != nil || got != nil {
		t.Fatal("production consulted a development authority", err)
	}
}
