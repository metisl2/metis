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
	"github.com/metisl2/metis/l1source/checkpoint"
)

const archiveCheckpointNetwork = "0xb82fb01d1d88019c7b2c93996cc525080bb887be3616924ed01916eda0396e1e"

func TestReplayCheckpointVerify(t *testing.T) {
	vectors := filepath.Join("..", "..", "spec", "testvectors", "checkpoint-history")
	for _, tt := range []struct {
		name, id, want string
	}{
		{"fulu", "0xd6190ee1415d645652a87c931cc4aabf22d0c017abff4273314a96a2b0c0c6f0",
			"17 0xc96d5d5c3446dc60ade9ae16663eb2816291ee1bb3fc4aaee7362e519e46b88c"},
		{"gloas", "0xfe986fdf6ab640d8c5e014847f6abe8322c70e8a943d050a6346ecedf3953133",
			"140 0x22c2b11a6211031740772cddfafeff555a2cf8ad098a279664185a6b61c0be03"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			verify := func(version, network string, extra ...string) (string, error) {
				var out bytes.Buffer
				cmd := daCommand()
				cmd.SetOut(&out)
				args := []string{"settlement", "checkpoint", "verify",
					"--checkpoint-id", tt.id, "--gloas-epoch", "6",
					"--history-version", version, "--ethereum-genesis-hash", network,
					"--registration", filepath.Join(vectors, tt.name+"-registration.json"),
					filepath.Join(vectors, tt.name+"-recent.json"),
				}
				cmd.SetArgs(append(args, extra...))
				err := cmd.ExecuteContext(t.Context())
				return strings.TrimSpace(out.String()), err
			}
			if got, err := verify("1", archiveCheckpointNetwork); err != nil || got != tt.want {
				t.Fatalf("verified execution anchor %q, want %q: %v", got, tt.want, err)
			}
			if _, err := verify("2", archiveCheckpointNetwork); err == nil {
				t.Fatal("accepted different authenticated checkpoint version")
			}
			if _, err := verify("1", common.Hash{1}.Hex()); err == nil {
				t.Fatal("accepted different Ethereum execution network")
			}
			if _, err := verify("1", archiveCheckpointNetwork, "--preset", "minimal"); err == nil {
				t.Fatal("accepted different Registry preset")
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
			Verified               checkpoint.VerifiedAccepted
		}{AcceptedID: common.HexToHash(names[0]), Checkpoint: common.HexToHash(names[1])}
		image, err := genesis.BuildApproved(filepath.Join(dir, "source"), "../../contracts/out")
		if err != nil {
			t.Fatal(err)
		}
		record, err := l1sync.NativeAccepted(filepath.Join(dir, "route.json"), proofs, image, want.AcceptedID, want.Checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		want.Verified = record.Record()
		registered, err := jsonfile.Read[checkpoint.Registration](filepath.Join(proofs, want.Checkpoint.Hex()+".registration.json"))
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		cmd := daCommand()
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"settlement", "checkpoint", "verify-accepted",
			"--checkpoint-id", want.Checkpoint.Hex(), "--registration", filepath.Join(proofs, want.Checkpoint.Hex()+".registration.json"),
			"--preset", string(auth.Preset), "--gloas-epoch", strconv.FormatUint(auth.GloasEpoch, 10),
			"--ethereum-genesis-hash", auth.Genesis.Hex(), "--history-version", strconv.FormatUint(uint64(registered.HistoryVersion), 10),
			"--route", filepath.Join(dir, "route.json"), "--accepted-id", want.AcceptedID.Hex(), "--accepted-evidence",
			filepath.Join(proofs, want.AcceptedID.Hex()+"."+want.Checkpoint.Hex()+".evidence.json"),
		})
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(&out)
		decoder.DisallowUnknownFields()
		var got checkpoint.VerifiedAccepted
		if err := decoder.Decode(&got); err != nil || got != want.Verified {
			t.Fatalf("unexpected accepted record for %s: %+v, want %+v: %v", file, got, want.Verified, err)
		}
	}
}
