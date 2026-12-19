package node

import (
	"encoding/json"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Read the installed history and persisted validator signatures after both
// restarts. The replay record itself carries just the Bid and Result signatures.
func checkScheduleHistory(t *testing.T, n *Node, valDir string, heads ...protocol.Head) {
	t.Helper()
	db, err := storage.OpenSignerJournal(valDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	type step struct {
		Head                                                       protocol.Head
		Fork                                                       string
		Record, Header, Witness, OpenSignature, SelectionSignature hexutil.Bytes
	}
	steps := make([]step, len(heads))
	for i, head := range heads {
		a, err := n.ExportArchive(t.Context(), head.H)
		if err != nil || a.Head != head {
			t.Fatalf("installed header differs at H%d: %v", head.H, err)
		}
		r, err := protocol.DecodeRecord(a.Record)
		if err != nil {
			t.Fatal(err)
		}
		read := func(slot storage.SigningSlot) hexutil.Bytes {
			sig, err := slot.ReadSignature(db)
			if err != nil || sig == nil {
				t.Fatalf("missing historical signature at H%d: %v", head.H, err)
			}
			return hexutil.Bytes(*sig)
		}
		steps[i] = step{
			Head: head, Fork: n.config.LatestFork(r.Open.ExecutionTime).String(),
			Record: a.Record, Header: a.Header, Witness: a.Witness,
			OpenSignature:      read(storage.NewSigningSlot(protocol.OpenSigning, head.H, r.Open.Attempt)),
			SelectionSignature: read(storage.NewSigningSlot(protocol.SelectionSigning, head.H)),
		}
	}
	data, err := json.Marshal(struct {
		Upgrades []protocol.ProtocolUpgrade
		Steps    []step
	}{n.image.Schedule.Upgrades(), steps})
	if err != nil {
		t.Fatal(err)
	}
	checkGzipVector(t, "METIS_SCHEDULE_HISTORY_EXPORT", "", "schedule-history.json.gz", data)
}
