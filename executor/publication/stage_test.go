package publication

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/metisl2/metis/executor/imt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol/bridge"
)

func TestStageRootVector(t *testing.T) {
	root, err := jsonfile.Read[struct{ Identity bridge.RootIdentity }]("../../spec/testvectors/bridge/root.json")
	if err != nil {
		t.Fatal(err)
	}
	v, err := jsonfile.Read[struct {
		Accepted             checkpoint.VerifiedAccepted
		AcceptedID           common.Hash
		Account, Count, Root []hexutil.Bytes
		Manifest             Manifest
		Objects              map[string]hexutil.Bytes
	}]("../../spec/testvectors/executor/staged-root.json")
	if err != nil {
		t.Fatal(err)
	}
	nodes := func(values []hexutil.Bytes) [][]byte {
		out := make([][]byte, len(values))
		for i, b := range values {
			out[i] = b
		}
		return out
	}
	a := Authentication{Height: v.Accepted.H, Accepted: v.AcceptedID,
		Opening: bridge.OutboxOpening{Account: nodes(v.Account), Count: nodes(v.Count), Root: nodes(v.Root)}}
	path := t.TempDir()
	stage := filepath.Join(path, "objects")
	manifest := filepath.Join(stage, "manifests", v.Manifest.RootRef.Hex()+".json")
	inbox := filepath.Join(path, "inbox")
	record := v.Accepted.RecordABI()
	// Interrupt at the Inbox handoff after the immutable objects and manifest.
	if err := os.WriteFile(inbox, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.Stage(root.Identity, record, stage, inbox, true); err == nil {
		t.Fatal("staging succeeded with unavailable Inbox")
	}
	if _, err := os.Stat(manifest); err != nil {
		t.Fatalf("manifest was not committed before the Inbox handoff: %v", err)
	}
	if err := os.Remove(inbox); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.Stage(root.Identity, record, stage, inbox, true); err != nil {
			t.Fatal(err)
		}
	}
	m, err := jsonfile.Read[Manifest](manifest)
	if err != nil || m != v.Manifest {
		t.Fatalf("staged manifest = %+v, %v", m, err)
	}
	alternate := m
	alternate.TileFormatVersion++
	ref := imt.RootRefBytes(root.Identity, alternate.TileFormatVersion, m.Evidence)
	if tagged("ROOT_REF", ref) == m.RootRef || !bytes.Equal(ref[:32], root.Identity.SourceDomain[:]) || !bytes.Equal(ref[160:], m.Evidence[:]) || alternate.Tree != m.Tree {
		t.Fatal("tile format must isolate RootRefs and retain the on-chain identity")
	}
	for key, expected := range v.Objects {
		raw, err := os.ReadFile(filepath.Join(stage, key))
		if err != nil || !bytes.Equal(raw, expected) {
			t.Fatalf("incorrect staged object %s: %v", key, err)
		}
	}
	task, err := jsonfile.Read[Task](filepath.Join(inbox, m.RootRef.Hex()+".json"))
	if err != nil || task != (Task{m, a.Height, stage, true}) {
		t.Fatalf("staged task = %+v, %v", task, err)
	}
	// A later Accepted endpoint can supply the same checkpoint. Both
	// immutable references must survive retries without overwriting the first.
	a.Height++
	a.Accepted[0] ^= 1
	next := v.Accepted
	next.H = a.Height
	if err := a.Stage(root.Identity, next.RecordABI(), stage, inbox, true); err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(stage, "v1/root-evidence", m.Evidence.Hex()+".bin")
	if err := os.WriteFile(evidence, []byte{1}, 0600); err != nil {
		t.Fatal(err)
	}
	a.Height, a.Accepted = v.Accepted.H, v.AcceptedID
	if err := a.Stage(root.Identity, record, stage, inbox, true); err == nil {
		t.Fatal("staging accepted conflicting evidence bytes")
	}

	files, err := os.ReadDir(inbox)
	if err != nil || len(files) != 2 {
		t.Fatalf("conflict exposed another task: %v, %v", files, err)
	}
}

func TestStagingDirectoryRetriesParentSync(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "parent")
	child := filepath.Join(parent, "child")
	interrupted := errors.New("interrupted parent directory sync")
	err := ensureStagingDir(child, func(dir string) error {
		if dir == base {
			return interrupted
		}
		return nil
	})
	if !errors.Is(err, interrupted) {
		t.Fatalf("expected interrupted directory sync, got %v", err)
	}
	if _, err := os.Stat(child); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created the child before syncing its parent entry: %v", err)
	}

	var synced []string
	err = ensureStagingDir(child, func(dir string) error {
		synced = append(synced, dir)
		return nil
	})
	if err != nil || !slices.Equal(synced, []string{base, parent}) {
		t.Fatalf("expected retry to sync the existing parent entry before creating the child, got %v: %v", synced, err)
	}
}
