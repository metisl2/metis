package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source"
)

func TestReplayCheckpointVerify(t *testing.T) {
	vectors := filepath.Join("..", "..", "spec", "testvectors", "checkpoint-history")
	for _, tt := range []struct {
		name, id, want string
	}{
		{"fulu", "0x8ea980082377d7d66540e78760cc69faf5ad9af3d0d99fb36c9afd1a1d48bdd3",
			"17 0xc96d5d5c3446dc60ade9ae16663eb2816291ee1bb3fc4aaee7362e519e46b88c"},
		{"gloas", "0x2f7a9a14166abf33be9ef1f335b3ef346738094c29997f1e6f92df77e0f1a094",
			"140 0x22c2b11a6211031740772cddfafeff555a2cf8ad098a279664185a6b61c0be03"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := daCommand()
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"settlement", "checkpoint", "verify",
				"--checkpoint-id", tt.id, "--gloas-epoch", "6", "--registration", filepath.Join(vectors, tt.name+"-registration.json"),
				filepath.Join(vectors, tt.name+"-recent.json"),
			})
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(out.String()); got != tt.want {
				t.Fatalf("verified execution anchor %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReplayCheckpointAcceptedOutput(t *testing.T) {
	dir := os.Getenv("METIS_ACCEPTED_ARCHIVE")
	if dir == "" {
		t.Skip("requires accepted evidence archive")
	}
	auth, err := jsonfile.Read[l1source.Authority](filepath.Join(dir, "source", "authority.json"))
	if err != nil {
		t.Fatal(err)
	}
	proofs := filepath.Join(dir, "accepted-finality")
	results, err := filepath.Glob(filepath.Join(proofs, "*.evidence.json"))
	if err != nil || len(results) == 0 {
		t.Fatal("no accepted evidence", err)
	}
	for _, file := range results {
		names := strings.Split(filepath.Base(file), ".")
		want := struct {
			AcceptedID, Checkpoint common.Hash
			Verified               checkpointAcceptedOutput
		}{AcceptedID: common.HexToHash(names[0]), Checkpoint: common.HexToHash(names[1])}
		image, err := genesis.BuildApproved(filepath.Join(dir, "source"), "../../contracts/out")
		if err != nil {
			t.Fatal(err)
		}
		record, err := l1sync.NativeAccepted(filepath.Join(dir, "route.json"), proofs, image, want.AcceptedID, want.Checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		want.Verified = checkpointAcceptedOutput{record.Head, record.Outbox}
		var out bytes.Buffer
		cmd := daCommand()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"settlement", "checkpoint", "verify-accepted",
			"--checkpoint-id", want.Checkpoint.Hex(), "--registration", filepath.Join(proofs, want.Checkpoint.Hex()+".registration.json"),
			"--preset", string(auth.Preset), "--gloas-epoch", strconv.FormatUint(auth.GloasEpoch, 10),
			"--route", filepath.Join(dir, "route.json"), "--accepted-id", want.AcceptedID.Hex(), "--accepted-evidence",
			filepath.Join(proofs, want.AcceptedID.Hex()+"."+want.Checkpoint.Hex()+".evidence.json"),
		})
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(&out)
		decoder.DisallowUnknownFields()
		var got checkpointAcceptedOutput
		if err := decoder.Decode(&got); err != nil || got != want.Verified {
			t.Fatalf("unexpected accepted record for %s: %+v, want %+v: %v", file, got, want.Verified, err)
		}
	}
}
