package noderun

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/recoveryarchive"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
)

// The final height inherits Published. Deleting its association must not
// bypass the Accepted StateAnchor comparison at the end of an open range.
func TestRecoveredInheritEndpoint(t *testing.T) {
	fixture := os.Getenv("METIS_RETENTION_FIXTURE")
	if fixture == "" {
		t.Skip("requires the archived two-range settlement fixture")
	}
	s, batches, pair := recoveredSigningPrefix(t, fixture)
	if _, err := recoveryarchive.RestoreSettlement(t.Context(), s.image, pair[0].Root, s.node, batches[1]); err != nil {
		t.Fatal(err)
	}
	parent, err := s.node.History().InstalledPublication(4)
	if err != nil || parent == nil {
		t.Fatal("missing H4 Published parent", err)
	}
	r, err := s.node.Records().InstalledPublicReplay(5)
	if err != nil || s.node.Head().H != 5 || r.Body().BuildContext().PublicationPlan != parent.AnchorRoot {
		t.Fatal("missing H5 INHERIT", err)
	}
	// The first row of this interval may also be verified natively. A
	// supplementary proof must not turn a torn interval into a valid suffix.
	proof, err := jsonfile.Read[l1source.History](filepath.Join(fixture, "history", "3.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.node.RestoreHistoryCoverage(3, &proof); err != nil {
		t.Fatal(err)
	}
	if err = s.node.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		missing uint64
		reason  string
	}{
		{5, "incomplete History recovery interval"},
		{3, "unsigned replay missing finalized publication"},
	} {
		t.Run(fmt.Sprintf("missing_H%d", tc.missing), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS(s.dataDir)); err != nil {
				t.Fatal(err)
			}
			db, err := pebble.New(filepath.Join(dir, "genesis", "cl"), 16, 16, "", false)
			if err != nil {
				t.Fatal(err)
			}
			key := binary.BigEndian.AppendUint64([]byte("history-replay/"), tc.missing)
			if has, err := db.Has(key); err != nil || !has {
				_ = db.Close()
				t.Fatal("missing endpoint link", err)
			}
			if err = errors.Join(db.Delete(key), db.Close()); err != nil {
				t.Fatal(err)
			}
			if n, err := node.OpenNodeContext(t.Context(), dir, s.image); err == nil {
				_ = n.Close()
				t.Fatal("missing link bypassed Accepted endpoint verification")
			} else if !strings.Contains(err.Error(), fmt.Sprintf("restore height %d: %s", tc.missing, tc.reason)) {
				t.Fatal(err)
			}
		})
	}
}
