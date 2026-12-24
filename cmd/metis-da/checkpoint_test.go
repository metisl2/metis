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

func TestReplayCheckpointVerify(t *testing.T) {
	vectors := filepath.Join("..", "..", "spec", "testvectors", "checkpoint-history", "minimal", "window")
	result, err := jsonfile.Read[struct{ Network, RecentID, HistoricalID, Anchor string }](filepath.Join(vectors, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"recent": result.RecentID, "historical": result.HistoricalID} {
		t.Run(name, func(t *testing.T) {
			verify := func(version, network, preset string) (string, error) {
				var out bytes.Buffer
				cmd := daCommand()
				cmd.SetOut(&out)
				args := []string{"settlement", "checkpoint", "verify",
					"--checkpoint-id", id, "--preset", preset,
					"--history-version", version, "--ethereum-genesis-hash", network,
					"--registration", filepath.Join(vectors, name+"-registration.json"),
					filepath.Join(vectors, name+"-opening.json"),
				}
				cmd.SetArgs(args)
				err := cmd.ExecuteContext(t.Context())
				return strings.TrimSpace(out.String()), err
			}
			if got, err := verify("1", result.Network, "minimal"); err != nil || got != result.Anchor {
				t.Fatalf("verified execution anchor %q, want %q: %v", got, result.Anchor, err)
			}
			if _, err := verify("2", result.Network, "minimal"); err == nil {
				t.Fatal("accepted different authenticated checkpoint version")
			}
			if _, err := verify("1", common.Hash{1}.Hex(), "minimal"); err == nil {
				t.Fatal("accepted different Ethereum execution network")
			}
			if _, err := verify("1", result.Network, "mainnet"); err == nil {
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
			"--preset", string(auth.Preset),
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
