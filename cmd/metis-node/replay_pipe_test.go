//go:build darwin || linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/publication"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// Run the production command in a subprocess. A closed reader can terminate
// the process on its first stdout write without running any further defers.
func TestFinalizedPipeCLI(t *testing.T) {
	const child = "METIS_TEST_REPLAY_CLI"
	if os.Getenv(child) != "" {
		os.Args = append([]string{"metis-node"}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestFinalizedPipeCLI$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), child+"=1")
		return cmd
	}
	t.Chdir("../..")
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	testarchive.Extract(t, "internal/noderun/testdata/mounted-update.tar.gz", root)
	source, route := filepath.Join(root, "source"), filepath.Join(root, "route.json")
	img, err := genesis.BuildApproved(source, "contracts/out")
	must(err)
	evidence := filepath.Join(root, "finality")
	idx, err := jsonfile.Read[publication.Index](filepath.Join(evidence, "publications.json"))
	must(err)
	pubs, err := publication.VerifyFinalized(ctx, img, route, evidence, 18, idx.AcceptedID, publication.ExactEndpoint)
	must(err)
	if len(pubs) != 5 || pubs[0].Accepted.H != 1 || pubs[1].Accepted.H != 7 {
		t.Fatal("expected H1 and H7 as the first two endpoints")
	}
	records, alternate := filepath.Join(root, "history"), filepath.Join(root, "alternate")
	must(os.CopyFS(alternate, os.DirFS(records)))
	sibling, err := os.ReadFile(filepath.Join(records, "2.conflict.json"))
	must(err)
	must(os.WriteFile(filepath.Join(alternate, "2.history.json"), sibling, 0600))
	prior, err := jsonfile.Read[l1source.History](filepath.Join(records, "2.history.json"))
	must(err)
	incoming, err := jsonfile.Read[l1source.History](filepath.Join(alternate, "2.history.json"))
	must(err)
	if reflect.DeepEqual(prior, incoming) {
		t.Fatal("identical openings")
	}
	a := img.SourceAuthority()
	responses := make(map[string][]hexutil.Bytes)
	for i, name := range []string{"first", "enabled"} {
		pos := pubs[i].Batches[0].BeaconBlobs[0][0]
		path := fmt.Sprintf("/eth/v1/beacon/blobs/%d", (pos.Timestamp-a.BeaconGenesis.Time)/a.SlotSeconds)
		data := responses[path]
		for len(data) <= pos.Index {
			data = append(data, nil)
		}
		data[pos.Index], err = os.ReadFile(filepath.Join(root, name+".blobs"))
		must(err)
		responses[path] = data
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string][]hexutil.Bytes{"data": responses[r.URL.Path]})
	})
	b0, b1 := httptest.NewServer(handler), httptest.NewServer(handler)
	defer b0.Close()
	defer b1.Close()
	refs := filepath.Join(root, "references.json")
	data, err := json.Marshal(map[string]string{"BN0": b0.URL, "BN1": b1.URL, "EL0": b0.URL + "/el", "EL1": b1.URL + "/el"})
	must(err)
	must(os.WriteFile(refs, data, 0600))
	for _, name := range []string{"normal", "closed_reader"} {
		t.Run(name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dst := t.TempDir()
			signed := func(h string, extra ...string) ([]byte, error) {
				args := []string{"replay", "signed", "--network", source, "--datadir", dst, "--records", records, "--through", h}
				return command(append(args, extra...)...).Output()
			}
			initial, err := signed("2")
			check(err)
			var before protocol.Head
			check(json.Unmarshal(initial, &before))
			if before.H != 2 {
				t.Fatal("initial CLI import did not reach H2")
			}
			cmd := command("replay", "finalized", "--network", source, "--datadir", dst, "--route", route,
				"--history", alternate, "--l1-evidence", evidence, "--l1-references", refs, "--through", "18", "--accepted-id", idx.AcceptedID.Hex(), "--resume")
			var log bytes.Buffer
			cmd.Stderr = &log
			var output bytes.Buffer
			cmd.Stdout = &output
			if name == "closed_reader" {
				reader, writer, err := os.Pipe()
				check(err)
				check(reader.Close())
				defer func() { _ = writer.Close() }()
				cmd.Stdout = writer
			}
			err = cmd.Run()
			if err == nil || cmd.ProcessState == nil {
				t.Fatal("expected CLI error", err)
			}
			if name == "normal" {
				var report struct {
					Gap struct {
						Height uint64
						Reason string
					}
				}
				if json.Unmarshal(output.Bytes(), &report) != nil || report.Gap.Height != 2 || !strings.Contains(report.Gap.Reason, consensus.ErrSafetyHalt.Error()) {
					t.Fatal("expected H2 authenticated conflict", output.String(), log.String())
				}
			}
			db, err := pebble.New(filepath.Join(dst, "genesis", "cl"), 16, 16, "", true)
			check(err)
			raw, err := storage.ReadConflictEvidence(db)
			check(errors.Join(err, db.Close()))
			var pair struct{ Prior, Incoming l1source.History }
			check(json.Unmarshal(raw, &pair))
			if !reflect.DeepEqual(prior, pair.Prior) || !reflect.DeepEqual(incoming, pair.Incoming) {
				t.Fatal("installed evidence did not match the two original H2 inputs")
			}
			out, retry := signed("3", "--resume")
			n, err := node.OpenNode(dst, img)
			check(err)
			head, halted := n.Head(), n.Halted()
			check(n.Close())
			var exit *exec.ExitError
			stopped := errors.As(retry, &exit) && bytes.Contains(exit.Stderr, []byte(consensus.ErrSafetyHalt.Error()))
			t.Logf("signed --resume --through 3: %v, reports halt=%t; reopened H%d, halt=%t", retry, stopped, head.H, halted)
			if !stopped || len(out) != 0 || head != before || !halted {
				t.Fatal("standalone CLI failed to preserve the authenticated H2 halt")
			}
		})
	}
}
