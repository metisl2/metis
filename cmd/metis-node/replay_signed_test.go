package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func TestSignedResumeHistoryCLI(t *testing.T) {
	t.Chdir("../..")
	root := t.TempDir()
	testarchive.Extract(t, "internal/noderun/testdata/settlement-conflict.tar.gz", root)
	source, records := filepath.Join(root, "source"), filepath.Join(root, "history")
	img, err := genesis.BuildApproved(source, defaultArtifacts)
	if err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(records, "2.history.json")
	valid, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	conflict, err := os.ReadFile(filepath.Join(records, "2.conflict.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, through     string
		explicit, success bool
	}{
		{"default overlap", "2", false, false}, {"default advance", "3", false, false},
		{"separate overlap", "2", true, false}, {"separate advance", "3", true, false},
		{"valid default", "3", false, true}, {"valid separate", "3", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			run := func(through string, extra ...string) ([]byte, error) {
				cmd := nodeCommand()
				cmd.SilenceUsage = true
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(io.Discard)
				cmd.SetArgs(append([]string{"replay", "signed", "--network", source, "--datadir", dst, "--records", records, "--through", through}, extra...))
				err := cmd.ExecuteContext(t.Context())
				return out.Bytes(), err
			}
			write := func(path string, data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(original, valid)
			out, err := run("2")
			var before protocol.Head
			if err != nil || json.Unmarshal(out, &before) != nil || before.H != 2 {
				t.Fatal("initial signed import", string(out), err)
			}
			args := []string{"--resume"}
			path := original
			if tc.explicit {
				dir := t.TempDir()
				args = append(args, "--history", dir)
				if err := os.CopyFS(dir, os.DirFS(records)); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(dir, "2.history.json")
				// Only the explicit directory has valid History for both the
				// installed H2 and the incoming H3.
				write(original, conflict)
				next := filepath.Join(records, "3.history.json")
				saved, err := os.ReadFile(next)
				if err != nil {
					t.Fatal(err)
				}
				defer write(next, saved)
				write(next, []byte("{}"))
			}
			if tc.success {
				out, err := run(tc.through, args...)
				var got protocol.Head
				if err != nil || json.Unmarshal(out, &got) != nil || got.H != 3 {
					t.Fatal("valid resume did not advance", string(out), err)
				}
				n, err := node.OpenNode(dst, img)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = n.Close() }()
				if n.Head() != got || n.Halted() {
					t.Fatal("lost valid resume on restart")
				}
				return
			}
			check := func(data []byte, halt bool) {
				t.Helper()
				write(path, data)
				out, err := run(tc.through, args...)
				if err == nil || errors.Is(err, consensus.ErrSafetyHalt) != halt || len(out) != 0 {
					t.Fatalf("unexpected resume output %s or error %v", out, err)
				}
				n, err := node.OpenNode(dst, img)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = n.Close() }()
				if n.Head() != before || n.Halted() != halt {
					t.Fatal("unexpected persisted head or halt", n.Head(), n.Halted())
				}
			}
			check([]byte("{}"), false)
			if tc.through == "2" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				out, err := run(tc.through, args...)
				var got protocol.Head
				if err != nil || json.Unmarshal(out, &got) != nil || got != before {
					t.Fatal("missing optional overlap opening", err)
				}
			}
			check(conflict, true)
		})
	}
}
