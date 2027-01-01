package p2p

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/internal/testgenesis"
	metisnode "github.com/metisl2/metis/node"
)

func TestSnapshotHeaderRange(t *testing.T) {
	run := os.Getenv("METIS_SNAPSHOT_RUN")
	if run == "" {
		t.Skip("requires snapshot followed by DA replay")
	}
	n, err := metisnode.OpenNode(filepath.Join(run, "full"), testgenesis.Approved(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	base, ok := n.SnapshotHead()
	if !ok {
		t.Fatal("missing snapshot")
	}
	for _, q := range []HeaderRangeRequest{{Start: 1, Limit: 1}, {Start: base.H + 1, Limit: 1, Parent: base.BlockID}} {
		raw, err := q.EncodePage(n.TransportRecords(), n.Records().SignedHeaderAt)
		if err != nil {
			t.Fatal(err)
		}
		var page HeaderPage
		if err = Decode(raw, &page); err != nil {
			t.Fatal(err)
		}
		if page.First != base.H+1 || q.Start == 1 && len(page.Headers) != 0 || q.Start == page.First && (len(page.Headers) != 1 || page.Headers[0].Header.Height != q.Start) {
			t.Fatal("incorrect signed history service range")
		}
	}
}
