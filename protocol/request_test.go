package protocol

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

func TestHubPrefixVectors(t *testing.T) {
	f, err := os.Open("../spec/testvectors/hub-prefix.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := z.Close(); err != nil {
			t.Error(err)
		}
	}()
	var rows []struct {
		Name, Error string
		Data        hexutil.Bytes
		Request     struct {
			Sequence, Amount uint64
			Kind             RequestKind
			Values           [5]uint64
		}
	}
	if err = json.NewDecoder(z).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		t.Run(row.Name, func(t *testing.T) {
			schedule, _ := NewSchedule(1, 0, nil)
			got, err := schedule.DecodeRequestPrefix(row.Data)
			if row.Error != "" {
				if err == nil || err.Error() != row.Error {
					t.Fatalf("got %v, want %s", err, row.Error)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0].Sequence != row.Request.Sequence || got[0].Kind != row.Request.Kind ||
				got[0].GweiAmount != row.Request.Amount || got[0].Values != row.Request.Values {
				t.Fatalf("decoded %+v, want %+v: %v", got, row.Request, err)
			}
		})
	}
}

func TestStableHubRequestID(t *testing.T) {
	r := HubRequest{Instance: [32]byte{1}, Sequence: 1, Kind: CreateSequencer, EnqueuedExecutionTime: 1, EnqueuedHeight: 1}
	hub := RequestHubAddress()
	original := r.ID(hub)
	body, err := r.Encode()
	if err != nil {
		t.Fatal(err)
	}
	r.Entity = 64
	changed, err := r.Encode()
	if err != nil || changed == body || r.ID(hub) != original {
		t.Fatal("content and identity confused", err)
	}
	hub[0] ^= 1
	if r.ID(hub) == original {
		t.Fatal("Hub omitted")
	}
	r.Instance[0] ^= 1
	if r.ID(RequestHubAddress()) == original {
		t.Fatal("instance omitted")
	}
	r.Instance[0] ^= 1
	r.Sequence++
	if r.ID(RequestHubAddress()) == original {
		t.Fatal("sequence omitted")
	}
}
