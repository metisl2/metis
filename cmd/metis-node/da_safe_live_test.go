package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/dastore"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/replay/settled"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

func TestSafeDAReplayOnEthereum(t *testing.T) {
	work := os.Getenv("METIS_SAFE_REPLAY_RUN")
	if work == "" {
		t.Skip("requires the live settlement Safe scenario")
	}
	t.Chdir("../..")
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	accepted, err := jsonfile.Read[struct {
		AcceptedID, BlockHash common.Hash
	}](filepath.Join(work, "next.accepted.json"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := jsonfile.Read[protocol.Head](filepath.Join(work, "head.json"))
	if err != nil {
		t.Fatal(err)
	}
	refs, err := jsonfile.Read[struct{ BN0, EL0, BN1, EL1 string }](filepath.Join(work, "sources.json"))
	if err != nil {
		t.Fatal(err)
	}
	el, err := ethclient.DialContext(ctx, refs.EL0)
	if err != nil {
		t.Fatal(err)
	}
	defer el.Close()
	inclusion, err := el.HeaderByHash(ctx, accepted.BlockHash)
	if err != nil {
		t.Fatal(err)
	}
	beforeAcceptance := new(big.Int).Sub(inclusion.Number, big.NewInt(1))
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	var inject, reorg atomic.Bool
	proxy := newSafeTestProxy(t, refs.EL1)
	replacement := json.RawMessage(`"0x` + beforeAcceptance.Text(16) + `"`)
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reorg.Load() {
			raw, err := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var request struct {
				JSONRPC string            `json:"jsonrpc"`
				Method  string            `json:"method"`
				ID      json.RawMessage   `json:"id"`
				Params  []json.RawMessage `json:"params"`
			}
			if json.Unmarshal(raw, &request) == nil && request.Method == "eth_getBlockByNumber" && len(request.Params) > 0 && string(request.Params[0]) == `"safe"` {
				// One reference withdraws its Safe suffix, including the
				// Accepted transaction, while leaving actual chain data intact.
				request.Params[0] = replacement
				raw, err = json.Marshal(request)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
			}
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(secondary.Close)
	refs.EL1 = secondary.URL
	referenceFile := filepath.Join(t.TempDir(), "refs.json")
	writeTestJSON(t, referenceFile, refs)
	target, err := jsonfile.Read[dastore.Target](os.Getenv("METIS_DA_ARCHIVE_CONFIG"))
	if err != nil {
		t.Fatalf("expected one development archive: %v", err)
	}
	store := newSafeTestProxy(t, target.Endpoint)
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if inject.Load() && r.Method == http.MethodGet {
			reorg.Store(true)
		}
		store.ServeHTTP(w, r)
	}))
	t.Cleanup(archive.Close)
	target.Endpoint = archive.URL
	archiveFile := filepath.Join(t.TempDir(), "archive.json")
	writeTestJSON(t, archiveFile, target)
	history := t.TempDir()
	witnesses, err := filepath.Glob(filepath.Join(work, "history", "*.history.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, witness := range witnesses {
		data, err := os.ReadFile(witness)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(history, filepath.Base(witness)), data, 0600); err != nil {
			t.Fatal(err)
		}
	}

	run := func(id common.Hash, config, witnesses string) (string, error) {
		var out bytes.Buffer
		cmd := nodeCommand()
		cmd.SilenceUsage = true
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"replay", "safe", "--network", filepath.Join(work, "source"), "--route", filepath.Join(work, "route.json"),
			"--l1-references", referenceFile, "--history", witnesses, "--archive-config", config,
			"--through", new(big.Int).SetUint64(want.H).String(), "--accepted-id", id.Hex()})
		if err := cmd.ExecuteContext(ctx); err != nil {
			return out.String(), err
		}
		return out.String(), nil
	}

	if os.Getenv("METIS_UNAPPROVED_SAFE") != "" {
		for _, tc := range []struct {
			dir string
			h   uint64
		}{{history, 3}, {t.TempDir(), 1}} {
			for {
				out, err := run(accepted.AcceptedID, archiveFile, tc.dir)
				if errors.Is(err, l1source.ErrReferencePending) && ctx.Err() == nil {
					time.Sleep(time.Second)
					continue
				}
				gap, ok := errors.AsType[*settled.Gap](err)
				if !ok || gap.Height != tc.h || out != "" || tc.h == 3 && !errors.Is(err, protocol.ErrMissingCandidate) {
					t.Fatalf("unapproved Safe H%d: %s %v", tc.h, out, err)
				}
				break
			}
		}
		if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
			t.Fatal("surviving Safe workspace", err)
		}
		return
	}
	// Wait for the real CL/EL Safe view to include the range and withdraw it
	// during the first archive read. At this point the acceptance is nonfinal.
	inject.Store(true)
	var lastErr error
	for {
		finalized, err := el.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
		if err != nil {
			t.Fatal(err)
		}
		if finalized.Number.Cmp(inclusion.Number) >= 0 {
			t.Fatalf("Accepted transaction finalized before the Safe-only replay check: %v", lastErr)
		}
		out, err := run(accepted.AcceptedID, archiveFile, history)
		if reorg.Load() {
			if !errors.Is(err, l1source.ErrReferencePending) || !strings.Contains(err.Error(), "common Ethereum Safe view changed") || out != "" {
				t.Fatalf("withdrawn Safe view produced a result %q: %v", out, err)
			}
			break
		}
		if err == nil || out != "" {
			t.Fatalf("Safe replay bypassed the archive: %q, %v", out, err)
		}
		lastErr = err
		select {
		case <-ctx.Done():
			t.Fatalf("Safe settlement never reached replay: %v", err)
		case <-time.After(time.Second):
		}
	}
	inject.Store(false)
	reorg.Store(false)
	// After removing the fault, both Beacon references must have a usable
	// finality update before the command can compare IDs. A pending reference
	// proves neither the positive nor the negative case. Only retry an empty
	// response under the same deadline, and never retry the injected reorg.
	confirmed := func(id common.Hash, config, witnesses string) (string, error) {
		for {
			out, err := run(id, config, witnesses)
			if out != "" || !errors.Is(err, l1source.ErrReferencePending) {
				return out, err
			}
			select {
			case <-ctx.Done():
				return out, err
			case <-time.After(time.Second):
			}
		}
	}
	// The checks have independent commands and scratch directories.
	// Start all of them after the injected withdrawal is cleared so neither
	// full replay consumes the other checks' window for a usable reference.
	type response struct {
		out string
		err error
	}
	var archived, beacon, wrong, missing response
	empty := t.TempDir()
	var checks sync.WaitGroup
	checks.Go(func() { archived.out, archived.err = confirmed(accepted.AcceptedID, archiveFile, history) })
	checks.Go(func() { beacon.out, beacon.err = confirmed(accepted.AcceptedID, "", history) })
	checks.Go(func() { wrong.out, wrong.err = confirmed(common.Hash{42}, archiveFile, history) })
	checks.Go(func() { missing.out, missing.err = confirmed(accepted.AcceptedID, archiveFile, empty) })
	checks.Wait()
	out, err := archived.out, archived.err
	type safeReplayResult struct {
		SafeView, TargetAcceptedID common.Hash
		ProvisionalHead            protocol.Head
	}
	var got safeReplayResult
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.SafeView == (common.Hash{}) || got.TargetAcceptedID != accepted.AcceptedID || got.ProvisionalHead != want {
		t.Fatalf("confirmed provisional replay differs from signed head: %q, %v", out, err)
	}
	reported, err := el.HeaderByHash(ctx, got.SafeView)
	if err != nil || reported.Number.Cmp(inclusion.Number) < 0 {
		t.Fatalf("reported Ethereum block predates the selected acceptance: %v", err)
	}
	beaconOnly, err := beacon.out, beacon.err
	var fromBeacon safeReplayResult
	if err != nil || json.Unmarshal([]byte(beaconOnly), &fromBeacon) != nil || fromBeacon.SafeView == (common.Hash{}) || fromBeacon.TargetAcceptedID != accepted.AcceptedID || fromBeacon.ProvisionalHead != want {
		t.Fatalf("Beacon-only replay differs from signed head: %q, %v", beaconOnly, err)
	}
	if out, err := wrong.out, wrong.err; err == nil || !strings.Contains(err.Error(), "different AcceptedID") || out != "" {
		t.Fatalf("wrong AcceptedID produced a result %q: %v", out, err)
	}
	if gap, ok := errors.AsType[*settled.Gap](missing.err); !ok || gap.Height != 1 || gap.BlobIndex != nil || missing.out != "" {
		t.Fatalf("expected missing native UPDATE at H1, got %q: %v", missing.out, missing.err)
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Fatalf("temporary Safe replay state survived: %v, %v", entries, err)
	}
	t.Logf("Safe replay confirmed %s at H%d/E%d under %s and discarded the withdrawn view", got.TargetAcceptedID, got.ProvisionalHead.H, got.ProvisionalHead.E, got.SafeView)
}

func newSafeTestProxy(t *testing.T, endpoint string) *httputil.ReverseProxy {
	t.Helper()
	target, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return httputil.NewSingleHostReverseProxy(target)
}

func writeTestJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}
