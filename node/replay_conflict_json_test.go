package node

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func TestSettlementConflictJSON(t *testing.T) {
	dir := t.TempDir()
	testarchive.Extract(t, "../spec/testvectors/consensus-history.tar.gz", dir, "1.ssz", "2.ssz", "3.ssz")
	id, anchor, evidence := common.Hash{5}, l1source.Anchor{Number: 123, Execution: common.Hash{7}}, new(publication.Evidence)
	for _, file := range []string{"1.ssz", "2.ssz", "3.ssz"} {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		signed, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		f, err := signed.NativeReplay()
		if err != nil {
			t.Fatal(err)
		}
		check := func(native *protocol.NativeReplay, original []byte) {
			t.Helper()
			got, err := settlementConflict(id, f.Public(), native, anchor, evidence)
			if err != nil {
				t.Fatal(err)
			}
			// Preserve the old field names and distinguish null from an empty delivery.
			want, err := json.Marshal(struct {
				AcceptedID common.Hash
				Record     struct {
					OriginalInput []byte
					Header        protocol.ResultHeader
				}
				Anchor   l1source.Anchor
				Evidence *publication.Evidence
			}{id, struct {
				OriginalInput []byte
				Header        protocol.ResultHeader
			}{original, signed.Header}, anchor, evidence})
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%s conflict record, native=%t: %v", file, native != nil, err)
			}
		}
		check(&f, append([]byte{}, signed.OriginalInput...))
		if file == "3.ssz" {
			check(nil, nil)
		}
	}
}
