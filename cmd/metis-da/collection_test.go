package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
)

func TestCollectionOptions(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		flags        []string
		wait         time.Duration
		target       da.BatchTarget
	}{
		{"no timer", `{}`, nil, 0, da.BatchTarget{Blobs: 6, MinLastBlobBytes: 113_792}},
		{"untimed custom target", `{"TargetBatchBlobs":2,"MinLastBlobFillPercent":0}`,
			[]string{"--target-batch-blobs", "2", "--min-last-blob-fill-percent", "0"},
			0, da.BatchTarget{Blobs: 2, MinLastBlobBytes: 1}},
		{"size defaults", `{"MaxCollectDuration":"17m"}`, []string{"--max-collect-duration", "17m"},
			17 * time.Minute, da.BatchTarget{Blobs: 6, MinLastBlobBytes: 113_792}},
		{"zero fill", `{"MaxCollectDuration":"5m","MinLastBlobFillPercent":0}`,
			[]string{"--max-collect-duration", "5m", "--min-last-blob-fill-percent", "0"},
			5 * time.Minute, da.BatchTarget{Blobs: 6, MinLastBlobBytes: 1}},
		{"largest batch", `{"MaxCollectDuration":"1m","TargetBatchBlobs":256}`,
			[]string{"--max-collect-duration", "1m", "--target-batch-blobs", "256"},
			time.Minute, da.BatchTarget{Blobs: 256, MinLastBlobBytes: 113_792}},
		{"custom", `{"MaxCollectDuration":"45s","TargetBatchBlobs":1,"MinLastBlobFillPercent":62.5}`,
			[]string{"--max-collect-duration", "45s", "--target-batch-blobs", "1", "--min-last-blob-fill-percent", "62.5"},
			45 * time.Second, da.BatchTarget{Blobs: 1, MinLastBlobBytes: 81_280}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c runConfig
			if err := json.Unmarshal([]byte(tc.config), &c); err != nil {
				t.Fatal(err)
			}
			cmd := &cobra.Command{}
			flags := collectionFlags(cmd)
			if err := cmd.ParseFlags(tc.flags); err != nil {
				t.Fatal(err)
			}
			for name, read := range map[string]func() (da.CollectionPolicy, error){"config": c.collectionPolicy, "flags": flags} {
				p, err := read()
				if err != nil || p.MaxWait != tc.wait || p.BatchTarget != tc.target {
					t.Errorf("%s got wait %v target %+v: %v", name, p.MaxWait, p.BatchTarget, err)
				}
			}
		})
	}
	cmd := builderRunCommand()
	if err := cmd.ParseFlags([]string{"--archive=a", "--node=n", "--network=n", "--route=r"}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.ValidateRequiredFlags(); err != nil {
		t.Fatal("online Builder must allow omitting the time limit", err)
	}
}

func TestInvalidCollectionOptions(t *testing.T) {
	check := func(args []string, want string) {
		t.Helper()
		cmd := daCommand()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: want %q, got %v", args, want, err)
		}
	}
	file := filepath.Join(t.TempDir(), "da.json")
	for _, tc := range []struct{ config, want string }{
		{`{"Duration":"1m"}`, `unknown field "Duration"`},
		{`{"MaxCollectDuration":null}`, "MaxCollectDuration cannot be null"},
		{`{"TargetBatchBlobs":null}`, "TargetBatchBlobs cannot be null"},
		{`{"MinLastBlobFillPercent":null}`, "MinLastBlobFillPercent cannot be null"},
		{`{"MaxCollectDuration":""}`, "MaxCollectDuration"},
		{`{"MaxCollectDuration":"0s"}`, "MaxCollectDuration"},
		{`{"MaxCollectDuration":"-1s"}`, "MaxCollectDuration"},
		{`{"MaxCollectDuration":"10"}`, "MaxCollectDuration"},
		{`{"MaxCollectDuration":"1m","TargetBatchBlobs":0}`, "TargetBatchBlobs"},
		{`{"MaxCollectDuration":"1m","TargetBatchBlobs":1.5}`, "TargetBatchBlobs"},
		{`{"MaxCollectDuration":"1m","MinLastBlobFillPercent":-1}`, "MinLastBlobFillPercent"},
	} {
		if err := os.WriteFile(file, []byte(tc.config), 0600); err != nil {
			t.Fatal(err)
		}
		check([]string{"run", "--config", file}, tc.want)
	}
	for _, mode := range []string{"build", "run"} {
		args := []string{"builder", mode, "--archive", "a", "--route", "r", "--network", "n"}
		if mode == "run" {
			args = append(args, "--node", "node")
		} else {
			args = append(args, "--datadir", "d", "--through", "1")
		}
		for _, tc := range []struct{ flag, want string }{
			{"--duration=1m", "unknown flag"},
			{"--max-collect-duration=-1s", "MaxCollectDuration"},
			{"--max-collect-duration=0s", "MaxCollectDuration"},
			{"--target-batch-blobs=257", "TargetBatchBlobs"},
			{"--min-last-blob-fill-percent=100.01", "MinLastBlobFillPercent"},
			{"--min-last-blob-fill-percent=NaN", "MinLastBlobFillPercent"},
		} {
			check(append(args, tc.flag), tc.want)
		}
	}
}
