package dabuilder

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	preparedapi "github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

func builderHistory(t *testing.T) (map[uint64]protocol.Head, map[uint64][]byte, common.Hash) {
	t.Helper()
	t.Chdir("../..")
	ext := t.TempDir()
	testarchive.Extract(t, "spec/testvectors/consensus-history.tar.gz", ext)
	heads := map[uint64]protocol.Head{}
	wires := map[uint64][]byte{}
	var net common.Hash
	for i := uint64(1); i <= 5; i++ {
		raw, err := os.ReadFile(filepath.Join(ext, fmt.Sprintf("%d.ssz", i)))
		if err != nil {
			t.Fatal(err)
		}
		r, err := protocol.DecodeRecord(raw)
		if err != nil {
			t.Fatal(err)
		}
		heads[i-1] = r.BuildContext().Parent
		wires[i] = raw
		net = r.Header.NetworkInstanceID
	}
	return heads, wires, net
}

func TestBuilderDisplacedPrefix(t *testing.T) {
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	heads, wires, net := builderHistory(t)
	target := da.SettlementTarget{Instance: common.Hash{4}}
	for _, tc := range []struct {
		name    string
		through uint64
		next    bool
	}{
		{"online", 3, false},
		{"offline", 3, false},
		{"next", 3, true},
		{"offline before Accepted", 1, false},
		{"offline at Accepted", 2, false},
		{"next before Accepted", 1, true},
		{"next at Accepted", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, err := da.OpenArchive(dir, false)
			check(t, err)
			load := func(_ context.Context, h uint64) ([]byte, error) { return wires[h], nil }
			policy := da.CollectionPolicy{Through: 3, MaxWait: time.Minute, Compress: true, ReadInstalled: load}
			frozen, err := a.Collect(t.Context(), heads[2], target, v1Schedule, policy, load)
			check(t, err)
			stopped := errors.New("interrupted")
			_, err = a.Collect(t.Context(), heads[0], target, v1Schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
				if h == 2 {
					return nil, stopped
				}
				return load(ctx, h)
			})
			if !errors.Is(err, stopped) {
				t.Fatal(err)
			}
			check(t, a.Close())
			a, err = da.OpenArchive(dir, false)
			check(t, err)
			defer func() { _ = a.Close() }()
			deadline, parent, err := a.SealExpiredCollection(t.Context(), v1Schedule)
			check(t, err)
			if deadline.IsZero() || parent != heads[0] {
				t.Fatal("missing interrupted H1")
			}
			// A mismatched anchor cannot displace the prefix. Nor should
			// resuming the original parent reset its deadline.
			local := func(h uint64) (protocol.Head, error) { return heads[h], nil }
			wrong := heads[2]
			wrong.Time++
			if _, err := a.ResumeCovered(t.Context(), wrong, target, v1Schedule, local, nil); err == nil {
				t.Fatal("accepted a different local anchor")
			}
			if got, err := a.ResumeCovered(t.Context(), heads[0], target, v1Schedule, local, nil); err != nil || got != heads[0] {
				t.Fatal("lost the original cursor", got, err)
			}
			if d, _, err := a.SealExpiredCollection(t.Context(), v1Schedule); err != nil || !d.Equal(deadline) {
				t.Fatal("changed resumable prefix", d, err)
			}
			var probed bool
			installed := func(h uint64) (protocol.Head, error) {
				if h == frozen.Manifest.EndHeight {
					probed = true
					list, err := a.List(0)
					check(t, err)
					if len(list.IDs) != 2 {
						t.Fatal("H3 probed before sealing H1", list)
					}
				}
				return heads[h], nil
			}
			if tc.name == "online" {
				start := preparedapi.Start(net, target, preparedapi.Project(common.Hash{1}, heads[2]))
				b := buildCursor{
					archive: a, live: preparedapi.NewLive(a), schedule: v1Schedule,
					installed: func(_ context.Context, h uint64) (protocol.Head, error) { return installed(h) },
					route:     func(context.Context) (preparedapi.Cursor, protocol.Head, error) { return start, heads[2], nil },
				}
				ready, err := probeCollection(t.Context(), deadline, b.refresh)
				check(t, err)
				if !ready || b.head != heads[3] {
					t.Fatal("did not resume the selected H3 task", ready, b.head)
				}
			} else {
				var out bytes.Buffer
				policy.Through = tc.through
				check(t, buildRange(t.Context(), &out, a, v1Schedule, heads[2], target, policy, installed, tc.next))
				if tc.next && tc.through > 2 {
					var got da.Prepared
					check(t, json.Unmarshal(out.Bytes(), &got))
					if got.ID != frozen.ID || !got.PreparedAt.Equal(frozen.PreparedAt) {
						t.Fatal("did not return the original H3 task")
					}
				} else if out.Len() != 0 {
					t.Fatal("rebuilt an already frozen task")
				}
			}
			d, _, err := a.SealExpiredCollection(t.Context(), v1Schedule)
			check(t, err)
			if !d.IsZero() || probed != (tc.through > 2) {
				t.Fatal("expected H1 sealed and H3 probed only when requested", probed, d)
			}
			page, err := a.List(0)
			check(t, err)
			if len(page.IDs) != 2 {
				t.Fatal("missing frozen prefix", page)
			}
			for _, id := range page.IDs {
				p, err := a.Get(id)
				check(t, err)
				if id == frozen.ID {
					if !p.PreparedAt.Equal(frozen.PreparedAt) {
						t.Fatal("replaced the selected H3 task")
					}
				} else if p.Manifest.StartHeight != 1 || p.Manifest.EndHeight != 1 || !p.CollectionStartedAt.Add(policy.MaxWait).Equal(deadline) {
					t.Fatal("changed H1 or restarted its clock", p)
				}
			}
		})
	}
}

type committedTransport struct{ http.Handler }

func (h committedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result(), nil
}

func TestFollowTemporaryOutage(t *testing.T) {
	t.Chdir("../..")
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		_ = json.NewEncoder(w).Encode(struct{ Head protocol.Head }{})
	}))
	defer server.Close()
	if _, err := (commitSource{url: server.URL}).collection().next(t.Context(), 0); err != nil || calls.Load() != 2 {
		t.Fatal("temporary source lost", err, calls.Load())
	}
	raw, err := os.ReadFile("spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	schedule := v1Schedule
	root, err := protocol.HashTreeRoot(&rec.Header)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	testarchive.Extract(t, "spec/testvectors/normal-history.tar.gz", dir, "1.header.rlp", "2.ssz", "3.witness.rlp")
	headerBytes, err := os.ReadFile(filepath.Join(dir, "1.header.rlp"))
	if err != nil {
		t.Fatal(err)
	}
	var el types.Header
	if err = rlp.DecodeBytes(headerBytes, &el); err != nil {
		t.Fatal(err)
	}
	h := rec.Header
	head := protocol.Head{H: 1, E: el.Number.Uint64(), Time: h.Time, BlockID: common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root))), ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: el.Root}
	var contradiction atomic.Int32
	var swapped atomic.Bool
	reversed := *rec
	reversed.SignerKeys = []protocol.SigningKey{rec.SignerKeys[1], rec.SignerKeys[0]}
	wrongKeys, err := reversed.MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/committed/0" {
			_ = json.NewEncoder(w).Encode(struct{ Head protocol.Head }{rec.Open.Parent})
			return
		}
		if r.URL.Path != "/committed/1" {
			w.WriteHeader(503)
			return
		}
		entry := struct {
			Head            protocol.Head
			Record          []byte
			ExecutionHeader *types.Header
		}{head, raw, &el}
		if swapped.Load() {
			entry.Record = wrongKeys
		}
		switch contradiction.Load() {
		case 1:
			entry.Head.E++
		case 2:
			entry.Head.ExecutionRoot[0] ^= 1
		case 3:
			entry.ExecutionHeader = nil
		case 4:
			changed := types.CopyHeader(entry.ExecutionHeader)
			changed.Root[0] ^= 1
			entry.ExecutionHeader = changed
		}
		_ = json.NewEncoder(w).Encode(entry)
	}))
	defer source.Close()
	a, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	src := commitSource{url: source.URL, schedule: schedule}
	parent, target := rec.Open.Parent, da.SettlementTarget{Instance: common.Hash{4}}
	pairRecord := func(_ context.Context, h uint64) ([]byte, error) {
		if h == 1 {
			return raw, nil
		}
		return os.ReadFile(filepath.Join(dir, "2.ssz"))
	}
	frozenPair := func(t *testing.T, path string) (*da.Archive, da.Prepared) {
		t.Helper()
		store, err := da.OpenArchive(path, false)
		if err != nil {
			t.Fatal(err)
		}
		policy := da.CollectionPolicy{Through: 2, MaxWait: time.Minute}
		original, err := store.Collect(t.Context(), parent, target, schedule, policy, pairRecord)
		if err != nil || original.Manifest.EndHeight != 2 {
			t.Fatal("missing original H1-H2", err)
		}
		return store, original
	}

	t.Run("correct signer keys after restart", func(t *testing.T) {
		path := t.TempDir()
		collect := func(want int) error {
			store, err := da.OpenArchive(path, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			route := func(context.Context) (da.SettlementTarget, protocol.Head, error) { return target, parent, nil }
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			err = collectWhileCurrent(ctx, store, src, 100*time.Millisecond, parent, target, parent, route)
			page, readErr := store.List(0)
			if readErr != nil || len(page.IDs) != want {
				t.Fatalf("unexpected handoff after %v: %v, %v", err, page, readErr)
			}
			return err
		}
		swapped.Store(true)
		defer swapped.Store(false)
		if err := collect(0); err == nil || !strings.Contains(err.Error(), "H1") {
			t.Fatal("expected H1 rejection", err)
		}
		swapped.Store(false)
		if err := collect(1); err != nil {
			t.Fatal("corrected source could not resume", err)
		}
	})
	// With no accepted record the collection must not impose a sealing deadline.
	emptyCtx, stopEmpty := context.WithCancel(t.Context())
	_, err = a.Collect(emptyCtx, rec.Open.Parent, da.SettlementTarget{Instance: common.Hash{4}}, schedule, da.CollectionPolicy{Through: 2, MaxWait: time.Millisecond}, func(request context.Context, _ uint64) ([]byte, error) {
		if _, exists := request.Deadline(); exists {
			t.Fatal("empty batch started its timer")
		}
		stopEmpty()
		return nil, context.Canceled
	})
	stopEmpty()
	if !errors.Is(err, context.Canceled) {
		t.Fatal("unexpected empty completion", err)
	}
	page, err := a.List(0)
	if err != nil || len(page.IDs) != 0 {
		t.Fatal("empty batch published", page, err)
	}
	deadlineCheck, cancel := context.WithTimeout(t.Context(), time.Minute)
	p, err := a.Collect(deadlineCheck, parent, target, schedule, da.CollectionPolicy{Through: 2, MaxWait: 50 * time.Millisecond}, src.collection().next)
	cancel()
	if err != nil || p.Manifest.EndHeight != 1 || p.FinalizationStartedAt.Before(p.CollectionStartedAt.Add(50*time.Millisecond)) {
		t.Fatal("missed independent deadline", p.Manifest.EndHeight, err)
	}

	for _, status := range []int{http.StatusServiceUnavailable, http.StatusGone} {
		t.Run("source catches up without signatures/"+http.StatusText(status), func(t *testing.T) {
			ctx := t.Context()
			var signed, headersAfterGap atomic.Int32
			headers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/committed/0" {
					_ = json.NewEncoder(w).Encode(struct{ Head protocol.Head }{parent})
					return
				}
				if r.URL.Query().Get("form") != "header" {
					signed.Add(1)
					w.WriteHeader(status)
					return
				}
				if signed.Load() == 0 {
					http.NotFound(w, r)
					return
				}
				if headersAfterGap.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(struct {
					Head            protocol.Head
					ResultHeader    *protocol.ResultHeader
					ExecutionHeader *types.Header
				}{head, &rec.Header, &el})
			}))
			defer headers.Close()
			src := commitSource{url: headers.URL, schedule: schedule}
			start := preparedapi.Start(rec.Open.NetworkInstanceID, target, preparedapi.Project(common.Hash{}, parent))
			b := buildCursor{archive: a, live: preparedapi.NewLive(a), installed: src.installedHead, schedule: schedule,
				route: func(context.Context) (preparedapi.Cursor, protocol.Head, error) { return start, parent, nil }}
			if err := b.refresh(ctx); err != nil || b.head != parent {
				t.Fatal("source did not start at Genesis", err)
			}
			check, cancel := context.WithTimeout(ctx, 2*pollInterval)
			defer cancel()
			if err := collectWhileCurrent(check, a, src, time.Minute, parent, target, parent, b.probe); err != nil {
				t.Fatal("waited for a retired signature after the tail returned", err)
			}
			if headersAfterGap.Load() < 2 || status == http.StatusGone && signed.Load() != 1 {
				t.Fatal("failed to retry just the header after retirement", headersAfterGap.Load(), signed.Load())
			}
			if err := b.refresh(ctx); err != nil || b.head != head {
				t.Fatal("frozen batch not restored after catch-up", err)
			}
			page, err := b.live.Selected(ctx, start)
			if err != nil || len(page.Batches) != 1 || page.Batches[0] != preparedapi.Reference(p) {
				t.Fatal("changed frozen selection after catch-up", err)
			}
		})
	}

	t.Run("blocked header recheck honors deadline", func(t *testing.T) {
		ctx := t.Context()
		store, original := frozenPair(t, t.TempDir())
		defer func() { _ = store.Close() }()
		var unavailable, blocked atomic.Bool
		headers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/committed/2" {
				source.Config.Handler.ServeHTTP(w, r)
				return
			}
			if r.URL.Query().Get("form") != "header" {
				unavailable.Store(true)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if !unavailable.Load() {
				http.NotFound(w, r)
				return
			}
			blocked.Store(true)
			<-r.Context().Done()
		}))
		defer headers.Close()
		other := da.SettlementTarget{Instance: common.Hash{5}}
		route := func(context.Context) (da.SettlementTarget, protocol.Head, error) { return other, parent, nil }
		check, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		const duration = time.Second
		waiting := commitSource{url: headers.URL, schedule: schedule}
		if err := collectWhileCurrent(check, store, waiting, duration, parent, other, parent, route); err != nil {
			t.Fatal(err)
		}
		var sealed da.Prepared
		end, err := store.ResumeCovered(ctx, parent, other, schedule, src.installed(ctx), func(p da.Prepared, _ protocol.Head) { sealed = p })
		if err != nil || !blocked.Load() || end != head || sealed.FinalizationStartedAt.Before(sealed.CollectionStartedAt.Add(duration)) {
			t.Fatal("blocked recheck did not seal H1 at its original deadline", end.H, blocked.Load(), err)
		}
		if old, err := store.Get(original.ID); err != nil || !old.PreparedAt.Equal(original.PreparedAt) {
			t.Fatal("lost original H1-H2", err)
		}
	})

	const blocked = 0 // No response until the Builder cancels the read.
	for _, tc := range []struct {
		name       string
		duration   time.Duration
		lastWindow time.Duration
		status     int
		restart    bool
		optional   bool
	}{
		{"cross-target prefix", time.Minute, 0, http.StatusServiceUnavailable, false, false},
		{"cross-target prefix after restart", time.Minute, 0, http.StatusServiceUnavailable, true, false},
		{"short window", 2 * time.Second, 0, http.StatusServiceUnavailable, false, false},
		{"short window retired", 2 * time.Second, 0, http.StatusGone, true, false},
		{"short window blocked", 2 * time.Second, 0, blocked, false, false},
		{"short window blocked after restart", 2 * time.Second, 0, blocked, true, false},
		{"early catch-up", 8 * time.Second, 0, http.StatusServiceUnavailable, false, false},
		{"late catch-up", 8 * time.Second, 2 * time.Second, http.StatusServiceUnavailable, false, false},
		{"late catch-up after restart", 10 * time.Second, 4 * time.Second, http.StatusServiceUnavailable, true, false},
		{"blocked optional repair after restart", 3 * time.Second, 0, blocked, true, true},
		{"retired optional repair", time.Minute, 0, http.StatusGone, false, true},
	} {
		// Pebble pools flush tasks with channels across databases. A task
		// created on a synctest clock can be reused by a real-time writer
		// after restart. Keep the disk-backed deadline checks on one clock.
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := t.TempDir()
			store, original := frozenPair(t, path)
			defer func() { _ = store.Close() }()
			reopen := func() {
				t.Helper()
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := da.OpenArchive(path, false)
				if err != nil {
					t.Fatal(err)
				}
				store = reopened
			}
			if tc.optional {
				// Damage only the shorter H1 Batch. Its tail is installed,
				// while the intact H1-H2 alternative still awaits H2.
				short, err := store.Collect(ctx, parent, da.SettlementTarget{Instance: common.Hash{6}}, schedule,
					da.CollectionPolicy{Through: 1, MaxWait: time.Minute}, pairRecord)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				db, err := pebble.New(path, 16, 16, "", false)
				if err != nil {
					t.Fatal(err)
				}
				blob := binary.BigEndian.AppendUint32(append([]byte{'b'}, short.ID[:]...), 0)
				if err := errors.Join(db.Delete(blob), db.Close()); err != nil {
					t.Fatal(err)
				}
				store, err = da.OpenArchive(path, false)
				if err != nil {
					t.Fatal(err)
				}
			}
			signatures, err := store.PreparedInput(original.ID, 2, da.SignatureInput)
			if err != nil {
				t.Fatal(err)
			}
			// The H3 Witness supplies the independently recorded H2 Head and EL header.
			raw, err := os.ReadFile(filepath.Join(dir, "3.witness.rlp"))
			if err != nil {
				t.Fatal(err)
			}
			var w3 consensus.Witness
			if err := rlp.DecodeBytes(raw, &w3); err != nil {
				t.Fatal(err)
			}
			raw, err = os.ReadFile(filepath.Join(dir, "2.ssz"))
			if err != nil {
				t.Fatal(err)
			}
			second, err := protocol.DecodeRecord(raw)
			if err != nil {
				t.Fatal(err)
			}
			var signedReads, missing, caughtUp atomic.Int32
			var paused, waitForRead atomic.Bool
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				header := r.URL.Query().Get("form") == "header"
				repair := tc.optional && r.URL.Path == "/committed/1" && !header
				if r.URL.Path != "/committed/2" && !repair {
					source.Config.Handler.ServeHTTP(w, r)
					return
				}
				if !header {
					if tc.optional && r.URL.Path != "/committed/1" {
						t.Error("requested another signature after optional repair", r.URL.Path)
					}
					// Wait for a background 404 and a signed poll inside
					// the last window of the persisted H1 deadline.
					if tc.lastWindow > 0 {
						end, ok := r.Context().Deadline()
						if !ok || missing.Load() < 2 || time.Until(end) > tc.lastWindow {
							http.NotFound(w, r)
							return
						}
					}
					signedReads.Add(1)
					if tc.status == blocked {
						<-r.Context().Done()
						return
					}
					w.WriteHeader(tc.status)
					return
				}
				if signedReads.Load() == 0 || paused.Load() || waitForRead.Swap(false) {
					missing.Add(1)
					http.NotFound(w, r)
					return
				}
				caughtUp.Add(1)
				_ = json.NewEncoder(w).Encode(struct {
					Head            protocol.Head
					ResultHeader    *protocol.ResultHeader
					ExecutionHeader *types.Header
				}{w3.Parent, &second.Header, w3.EL.Headers[0]})
			})
			var url string
			if tc.lastWindow > 0 {
				prior := http.DefaultClient
				http.DefaultClient = &http.Client{Transport: committedTransport{handler}}
				defer func() { http.DefaultClient = prior }()
				url = "http://committed.test"
			} else {
				headers := httptest.NewServer(handler)
				defer headers.Close()
				url = headers.URL
			}
			src := newLiveSource(url, schedule, nil)
			other := da.SettlementTarget{Instance: common.Hash{5}}
			duration := tc.duration
			var saved, checked time.Time
			if tc.status == blocked && tc.restart {
				// Interrupt immediately after H1 is durable. The next process
				// requests an hour, but must still probe inside the original 2s.
				policy := da.CollectionPolicy{Through: 2, MaxWait: duration}
				_, err := store.Collect(ctx, parent, other, schedule, policy, func(ctx context.Context, h uint64) ([]byte, error) {
					if h == 2 {
						return nil, context.Canceled
					}
					return pairRecord(ctx, h)
				})
				if !errors.Is(err, context.Canceled) {
					t.Fatal("interrupt H1 prefix", err)
				}
				saved, _, err = store.SealExpiredCollection(ctx, schedule)
				if err != nil || saved.IsZero() {
					t.Fatal("missing durable deadline", err)
				}
				reopen()
				duration = time.Hour
			}
			route := func(ctx context.Context) (da.SettlementTarget, protocol.Head, error) {
				checked, _ = ctx.Deadline()
				return other, parent, nil
			}
			check, cancel := context.WithTimeout(ctx, tc.duration+probeTimeout)
			defer cancel()
			if tc.optional && tc.status == http.StatusGone {
				// With a full queue, Collect yields to the outer loop before
				// next can wait on H2. Only the Header may be polled again.
				live := preparedapi.NewLive(store)
				start := preparedapi.Start(rec.Open.NetworkInstanceID, target, preparedapi.Project(common.Hash{}, parent))
				ref := preparedapi.Reference(original)
				if err := live.Extend(start, []preparedapi.Ref{ref}, time.Now().Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
				src.capacity = &Capacity{MaxPendingBatches: 1, live: live, dir: path}
				paused.Store(true)
				for range 2 {
					prev := missing.Load()
					if err := collectWhileCurrent(check, store, src, duration, parent, other, parent, route); err != nil {
						t.Fatal(err)
					}
					if !live.Health().BacklogPaused || missing.Load() <= prev || signedReads.Load() != 1 {
						t.Fatalf("paused collection probed H2 %d times and requested retired H1 %d times", missing.Load(), signedReads.Load())
					}
				}
				start.Version, _ = live.Resume(start)
				start.After = ref.End
				live.Progress(start)
				// Keep the first probe after admission at 404 too. The
				// ordinary read must honor the optional repair's 410.
				waitForRead.Store(true)
				paused.Store(false)
			}
			if err := collectWhileCurrent(check, store, src, duration, parent, other, parent, route); err != nil {
				t.Fatal(err)
			}
			deadline, base, err := store.SealExpiredCollection(ctx, schedule)
			if err != nil || missing.Load() == 0 || signedReads.Load() != 1 || caughtUp.Load() == 0 {
				t.Fatalf("H2 probes before/after catch-up %d/%d, signed requests %d: %v", missing.Load(), caughtUp.Load(), signedReads.Load(), err)
			}
			if tc.optional && tc.status == http.StatusGone {
				if !deadline.IsZero() {
					t.Fatal("retired H1 started a new deadline")
				}
			} else if deadline.IsZero() || base != parent {
				t.Fatal("sealed or displaced the durable H1 prefix before reuse", deadline, base)
			}
			if tc.status == blocked && (!checked.Equal(deadline) || !saved.IsZero() && !saved.Equal(deadline)) {
				t.Fatal("parent probe did not use the durable deadline", saved, checked, deadline)
			}
			if tc.restart {
				reopen()
			}
			before := signedReads.Load()
			resume, stop := context.WithTimeout(ctx, probeTimeout)
			defer stop()
			err = collectWhileCurrent(resume, store, src, time.Hour, parent, other, parent, route)
			if err != nil || signedReads.Load() != before {
				t.Fatalf("retried unavailable H2 signatures %d times: %v", signedReads.Load()-before, err)
			}
			if deadline, _, err := store.SealExpiredCollection(ctx, schedule); err != nil || !deadline.IsZero() {
				t.Fatal("prefix remained active after selection", err)
			}
			for _, owner := range []da.SettlementTarget{target, other} {
				var reused da.Prepared
				end, err := store.ResumeCovered(ctx, parent, owner, schedule, src.installed(ctx), func(p da.Prepared, _ protocol.Head) { reused = p })
				if err != nil || end != w3.Parent || reused.ID != original.ID || !reused.PreparedAt.Equal(original.PreparedAt) {
					t.Fatal("lost frozen H1-H2 selection", owner, end, err)
				}
			}
			if got, err := store.PreparedInput(original.ID, 2, da.SignatureInput); err != nil || !bytes.Equal(got, signatures) {
				t.Fatal("lost frozen H2 signatures", err)
			}
		})
	}

	for i, name := range []string{"wrong execution number", "wrong execution root", "missing execution header", "substituted execution header"} {
		t.Run(name, func(t *testing.T) {
			contradiction.Store(int32(i + 1))
			ctx, cancel := context.WithTimeout(t.Context(), probeTimeout)
			defer cancel()
			if _, _, err := src.read(ctx, 1); err == nil || preparedapi.TemporarilyUnavailable(err) != (i == 2) {
				t.Fatal("unexpected committed source error", err)
			}
		})
	}
	t.Run("installed source matches admin source", func(t *testing.T) {
		checkInstalledCollection(t, raw, rec.Open.Parent, schedule, a, p)
	})
}

func checkInstalledCollection(t *testing.T, raw []byte, parent protocol.Head, schedule protocol.Schedule, a *da.Archive, p da.Prepared) {
	t.Helper()
	img, err := genesis.BuildApproved("spec/genesis", "contracts/out")
	if err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := img.Install(destination); err != nil {
		t.Fatal(err)
	}
	n, err := node.OpenNodeContext(t.Context(), destination, img)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(n.Import(t.Context(), raw), n.Close()); err != nil {
		t.Fatal(err)
	}
	offline, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = offline.Close() }()
	if err := node.WithOfflineRecords(destination, img, func(records chainview.Records) error {
		fromDisk := func(_ context.Context, h uint64) ([]byte, error) {
			return records.InstalledRecord(h)
		}
		local, err := offline.Collect(t.Context(), parent, da.SettlementTarget{Instance: common.Hash{4}},
			schedule, da.CollectionPolicy{Through: p.Manifest.EndHeight, MaxWait: 50 * time.Millisecond}, fromDisk)
		if err != nil {
			return err
		}
		if local.ID != p.ID || local.Manifest != p.Manifest {
			t.Fatal("offline and online collection produced different manifests")
		}
		for i := range local.BlobVersionedHashes {
			want, err := a.Blob(p.ID, uint32(i))
			if err != nil {
				return err
			}
			got, err := offline.Blob(local.ID, uint32(i))
			if err != nil || got != want {
				t.Fatalf("offline Blob %d differs from the online Blob: %v", i, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRoutePollingRecoversAtOriginalParent(t *testing.T) {
	target, accepted := da.SettlementTarget{Instance: common.Hash{1}}, protocol.Head{H: 3}
	changed := errors.New("changed")
	for _, fatal := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, stop := context.WithCancelCause(t.Context())
			watched := make(chan struct{})
			attempt := 0
			bad := errors.New("invalid route identity")
			go watchParent(ctx, stop, watched, changed, target, accepted, func(context.Context) (da.SettlementTarget, protocol.Head, error) {
				attempt++
				switch attempt {
				case 1:
					return da.SettlementTarget{}, protocol.Head{}, rpc.HTTPError{StatusCode: http.StatusServiceUnavailable}
				case 2:
					return target, accepted, nil
				default:
					if fatal {
						return da.SettlementTarget{}, protocol.Head{}, bad
					}
					return target, protocol.Head{H: 4}, nil
				}
			}, nil)
			<-watched
			expected := changed
			if fatal {
				expected = bad
			}
			if !errors.Is(context.Cause(ctx), expected) || attempt != 3 {
				t.Fatal(context.Cause(ctx), attempt)
			}
			stop(nil)
		})
	}
}

func TestParentChangeBeforeSeal(t *testing.T) {
	for _, duration := range []time.Duration{8 * time.Second, time.Minute} {
		t.Run(duration.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancelCause(t.Context())
				defer stop(nil)
				start := time.Now()
				// Admit the first record just before a regular parent check.
				// The deadline must never postpone an already scheduled check.
				admission := pollInterval - time.Second
				end := start.Add(admission + duration)
				deadlines := make(chan time.Time, 1)
				watched := make(chan struct{})
				changed := errors.New("changed")
				target, parent := da.SettlementTarget{Instance: common.Hash{1}}, protocol.Head{H: 3}
				var polls int
				go watchParent(ctx, stop, watched, changed, target, parent, func(check context.Context) (da.SettlementTarget, protocol.Head, error) {
					polls++
					if polls == 1 && time.Since(start) > pollInterval {
						t.Error("first admission delayed the parent check", time.Since(start))
					}
					if deadline, ok := check.Deadline(); !ok || !deadline.Equal(end) {
						t.Error("probe outside the collection deadline")
					}
					if time.Until(end) <= 2*time.Second {
						return target, protocol.Head{H: 4}, nil
					}
					return target, parent, nil
				}, deadlines)
				<-time.After(admission)
				deadlines <- end
				<-watched
				if !errors.Is(context.Cause(ctx), changed) || polls < 2 || time.Until(end) <= 0 {
					t.Fatalf("missed late parent change after %d probes: %v", polls, context.Cause(ctx))
				}
			})
		})
	}
}

func TestFollowServesPreparedDuringStartupOutage(t *testing.T) {
	t.Chdir("../..")
	dir := t.TempDir()
	store, err := da.OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	network, err := jsonfile.Read[struct{ Instance common.Hash }]("spec/genesis/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	instance := common.Hash{4}
	if err = store.Bind(network.Instance); err != nil {
		t.Fatal(err)
	}
	prepared, err := store.Collect(t.Context(), rec.Open.Parent, da.SettlementTarget{Instance: instance}, v1Schedule, da.CollectionPolicy{Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return raw, nil })
	if err != nil {
		t.Fatal(err)
	}
	other := da.SettlementTarget{Instance: common.Hash{5}}
	probe := func(context.Context, uint64) ([]byte, error) { return raw, nil }
	policy := da.CollectionPolicy{Through: 1, MaxWait: time.Second, ReadInstalled: probe}
	reused, err := store.Collect(t.Context(), rec.Open.Parent, other, v1Schedule, policy, func(context.Context, uint64) ([]byte, error) {
		t.Fatal("should not collect input again when the frozen carrier can be reused")
		return nil, nil
	})
	if err != nil || reused.ID != prepared.ID {
		t.Fatal("new target could not reuse the frozen batch", err)
	}
	_, oldRecords, err := recoverPrepared(store, prepared, v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	_, otherRecords, err := recoverPrepared(store, reused, v1Schedule)
	if err != nil || !oldRecords[0].EqualInputs(&otherRecords[0]) {
		t.Fatal("settlement target affected full Blob recovery", err)
	}
	// A different parent has one durable, unsealed record when the source goes away.
	records := testarchive.Records(t, "spec/testvectors/requests/TestRejectedKeyRevealReplay.json")
	second, err := protocol.DecodeRecord(records[1])
	if err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("collection interrupted")
	_, err = store.Collect(t.Context(), second.Open.Parent, other, v1Schedule, da.CollectionPolicy{Through: 3, MaxWait: time.Second}, func(_ context.Context, h uint64) ([]byte, error) {
		if h == 2 {
			return records[1], nil
		}
		return nil, interrupted
	})
	if !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer src.Close()
	genesis := "spec/genesis"
	route := filepath.Join(t.TempDir(), "route.json")
	writeRoute := func(id common.Hash) {
		raw, err := json.Marshal(struct{ Network, Instance common.Hash }{id, instance})
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(route, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeRoute(common.Hash{99})
	var listener strings.Builder
	if err = RunWorkers(t.Context(), dir, genesis, src.URL, route, "127.0.0.1:0", "", time.Minute, &listener, Capacity{}, nil); err == nil || !strings.Contains(err.Error(), "unexpected settlement deployment") || listener.Len() != 0 {
		t.Fatal("served an archive belonging to another deployment", err)
	}
	writeRoute(network.Instance)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, w := io.Pipe()
	defer func() { _ = r.Close() }()
	done := make(chan error, 1)
	go func() {
		err := RunWorkers(ctx, dir, genesis, src.URL, route, "127.0.0.1:0", "", time.Minute, w, Capacity{}, nil)
		_ = w.CloseWithError(err)
		done <- err
	}()

	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	id, err := prepared.Manifest.ID()
	if err != nil {
		t.Fatal(err)
	}
	data, err := preparedapi.ReadObject(ctx, "http://"+strings.TrimSpace(line)+"/batches/"+id.Hex(), da.MaxBatchBytes)
	if err != nil {
		t.Fatal(err)
	}
	var got da.Prepared
	if err = json.Unmarshal(data, &got); err != nil || got.Manifest.LastBlockID != prepared.Manifest.LastBlockID {
		t.Fatal("lost frozen batch", err)
	}

	read, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	api := "http://" + strings.TrimSpace(line) + "/batches"
	for {
		body, err := preparedapi.ReadObject(read, api, da.MaxBatchBytes)
		if err != nil {
			t.Fatal(err)
		}
		var page da.PreparedPage
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatal(err)
		}
		if len(page.IDs) == 2 {
			body, err := preparedapi.ReadObject(read, api+"/"+page.IDs[1].Hex(), da.MaxBatchBytes)
			var resumed da.Prepared
			if err != nil || json.Unmarshal(body, &resumed) != nil || resumed.Parent != second.Open.Parent ||
				resumed.Manifest.StartHeight != 2 || resumed.Manifest.EndHeight != 2 ||
				resumed.FinalizationStartedAt.Before(resumed.CollectionStartedAt.Add(time.Second)) {
				t.Fatal("wrong interrupted collection sealed", resumed.Manifest, err)
			}
			break
		}
		select {
		case <-read.Done():
			t.Fatal("interrupted collection missed its deadline", read.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}

	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	// A failing worker must cancel the API and wait for in-process reads before
	// releasing the directory. Both paths must expose the same frozen bytes
	// throughout a route outage.
	fatal := errors.New("publisher failed")
	var failed *preparedapi.Live
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close() }()
	err = RunWorkers(t.Context(), dir, genesis, src.URL, route, "127.0.0.1:0", "", time.Minute, writer, Capacity{}, func(ctx context.Context, live *preparedapi.Live) error {
		failed = live
		line, e := bufio.NewReader(reader).ReadString('\n')
		if e != nil {
			return e
		}
		remote := preparedapi.Remote("http://" + strings.TrimSpace(line))
		for _, source := range []preparedapi.Source{live, remote} {
			p, e := source.Manifest(ctx, id)
			if e != nil || p.Manifest != prepared.Manifest {
				return errors.New("frozen Manifest lost")
			}
			if _, e = source.Selected(ctx, preparedapi.Cursor{}); !errors.Is(e, preparedapi.ErrNotAvailable) {
				return errors.New("selected while disconnected")
			}
		}
		local, e := live.BlobBytes(ctx, id, 0)
		if e != nil {
			return e
		}
		httpBlob, e := remote.BlobBytes(ctx, id, 0)
		if e != nil || !bytes.Equal(local, httpBlob) {
			return errors.New("different Blob bytes")
		}
		return fatal
	})
	_ = writer.Close()
	if !errors.Is(err, fatal) || failed == nil || failed.Health().State != "Unavailable" || failed.Health().Stopped != "Publisher" || failed.Health().Ready {
		t.Fatal(err)
	}
	reopened, err := da.OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if got, err = reopened.Get(id); err != nil || got.Manifest.LastBlockID != prepared.Manifest.LastBlockID {
		t.Fatal("frozen batch changed after shutdown", got.Manifest, err)
	}
}

var v1Schedule, _ = protocol.NewSchedule(protocol.ProtocolV1, 0, nil)

func TestBacklogAdmissionAfterIdleWait(t *testing.T) {
	t.Chdir("../..")
	check := func(t *testing.T, e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	dir := t.TempDir()
	testarchive.Extract(t, "spec/testvectors/normal-history.tar.gz", dir, "1.ssz", "2.ssz", "1.header.rlp", "3.witness.rlp")
	raw1, e := os.ReadFile(filepath.Join(dir, "1.ssz"))
	check(t, e)
	raw2, e := os.ReadFile(filepath.Join(dir, "2.ssz"))
	check(t, e)
	elRaw, e := os.ReadFile(filepath.Join(dir, "1.header.rlp"))
	check(t, e)
	var el types.Header
	check(t, rlp.DecodeBytes(elRaw, &el))
	r1, e := protocol.DecodeRecord(raw1)
	check(t, e)
	r2, e := protocol.DecodeRecord(raw2)
	check(t, e)
	// The next Witness independently records both H2 heads.
	witness, err := os.ReadFile(filepath.Join(dir, "3.witness.rlp"))
	check(t, err)
	var third consensus.Witness
	check(t, rlp.DecodeBytes(witness, &third))
	el = *third.EL.Headers[0]
	h2 := third.Parent
	heads := []protocol.Head{r1.Open.Parent, r2.Open.Parent, h2}
	a, e := da.OpenArchive(t.TempDir(), false)
	check(t, e)
	defer func() { _ = a.Close() }()
	// The first batch may initialize KZG. Time each admission scenario separately.
	ctx := t.Context()
	live := preparedapi.NewLive(a)
	target := da.SettlementTarget{Instance: common.Hash{4}}
	start := preparedapi.Start(r1.Open.NetworkInstanceID, target, preparedapi.Project(common.Hash{}, heads[0]))
	b := buildCursor{archive: a, live: live, installed: func(ctx context.Context, h uint64) (protocol.Head, error) { return heads[h], nil }, schedule: v1Schedule, route: func(context.Context) (preparedapi.Cursor, protocol.Head, error) { return start, heads[0], nil }}
	_, e = a.Collect(ctx, heads[0], target, v1Schedule, da.CollectionPolicy{Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return raw1, nil })
	check(t, e)
	check(t, b.refresh(ctx))
	page, e := live.Selected(ctx, start)
	check(t, e)
	t.Run("full backlog permits reuse but no new signed read", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		var signed atomic.Int32
		var firstEL types.Header
		check(t, rlp.DecodeBytes(elRaw, &firstEL))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/committed/1" && r.URL.Query().Get("form") == "header" {
				_ = json.NewEncoder(w).Encode(struct {
					Head            protocol.Head
					ResultHeader    *protocol.ResultHeader
					ExecutionHeader *types.Header
				}{heads[1], &r1.Header, &firstEL})
				return
			}
			signed.Add(1)
			w.WriteHeader(http.StatusGone)
		}))
		defer srv.Close()
		limits := &Capacity{MaxPendingBatches: 1, live: live, dir: t.TempDir()}
		if live.Pending() != 1 {
			t.Fatal("expected full backlog")
		}
		src := commitSource{capacity: limits, url: srv.URL, schedule: v1Schedule}
		next := da.SettlementTarget{Instance: common.Hash{7}}
		probe := func(context.Context) (da.SettlementTarget, protocol.Head, error) { return next, heads[0], nil }
		for _, parent := range heads[:2] {
			check(t, collectWhileCurrent(ctx, a, src, time.Minute, parent, next, heads[0], probe))
		}
		covered, e := a.CoveredHead(heads[0], next, v1Schedule, func(h uint64) (protocol.Head, error) { return heads[h], nil })
		if e != nil || covered != heads[1] || signed.Load() != 0 || !live.Health().BacklogPaused {
			t.Fatalf("covered H%d, signed reads %d, health %+v: %v", covered.H, signed.Load(), live.Health(), e)
		}
	})
	for _, status := range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
		t.Run("first retry/"+http.StatusText(status), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			live.Progress(page.Cursor)
			limits := &Capacity{MaxPendingBatches: 1, live: live, dir: t.TempDir()}
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 1 {
					http.Error(w, "unexpected read at capacity", http.StatusInternalServerError)
					return
				}
				// A branch change withdraws Published credit before the first
				// successful read. No slot has been reserved for this retry.
				live.Progress(preparedapi.Cursor{})
				w.WriteHeader(status)
			}))
			defer srv.Close()
			src := newLiveSource(srv.URL, v1Schedule, limits)
			err := collectWhileCurrent(ctx, a, src, time.Minute, b.head, b.start.Target, b.accepted, b.probe)
			if err != nil || calls.Load() != 1 || !live.Health().BacklogPaused {
				t.Fatal("retried first record at capacity", calls.Load(), live.Health(), err)
			}
			deadline, _, err := a.SealExpiredCollection(ctx, v1Schedule)
			if err != nil || !deadline.IsZero() {
				t.Fatal("started collection during pause", deadline, err)
			}
		})
	}
	for _, reason := range []string{"backlog", "disk"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			live.Progress(page.Cursor)
			limits := &Capacity{MinFreeBytes: 1, MaxPendingBatches: 1, live: live, dir: t.TempDir()}
			if !limits.canStart() {
				t.Fatal("expected room for H2")
			}
			if live.Pending() != 0 {
				t.Fatal(live.Pending())
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/committed/2" {
					w.WriteHeader(404)
					return
				}
				// Capacity changes while the first read is outstanding.
				if reason == "disk" {
					if err := os.Remove(limits.dir); err != nil {
						t.Error(err)
					}
				} else {
					live.Progress(preparedapi.Cursor{})
				}
				_ = json.NewEncoder(w).Encode(struct {
					Head            protocol.Head
					Record          []byte
					ExecutionHeader *types.Header
				}{h2, raw2, &el})
			}))
			defer srv.Close()
			src := commitSource{capacity: limits, url: srv.URL, schedule: v1Schedule}
			e := collectWhileCurrent(ctx, a, src, 200*time.Millisecond, b.head, b.start.Target, b.accepted, b.probe)
			check(t, e)
			list, e := a.List(0)
			check(t, e)
			deadline, _, e := a.SealExpiredCollection(ctx, v1Schedule)
			check(t, e)
			health := live.Health()
			if health.BacklogPaused != (reason == "backlog") || health.DiskPaused != (reason == "disk") || len(list.IDs) != 1 || !deadline.IsZero() {
				t.Fatal("new collection admitted at capacity", live.Health(), len(list.IDs), deadline)
			}
		})
	}
	for _, reason := range []string{"backlog", "disk", "unavailable"} {
		t.Run("second record/"+reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			archive, err := da.OpenArchive(t.TempDir(), false)
			check(t, err)
			defer func() { _ = archive.Close() }()
			live.Progress(page.Cursor)
			limits := &Capacity{MinFreeBytes: 1, MaxPendingBatches: 1, live: live, dir: t.TempDir()}
			readSecond := false
			var firstEL types.Header
			check(t, rlp.DecodeBytes(elRaw, &firstEL))
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var h int
				switch r.URL.Path {
				case "/committed/1":
					h = 1
				case "/committed/2":
					h = 2
					readSecond = true
					switch reason {
					case "backlog":
						live.Progress(preparedapi.Cursor{})
					case "disk":
						limits.MinFreeBytes = ^uint64(0)
					case "unavailable":
						check(t, os.Remove(limits.dir))
					}
				default:
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(struct {
					Head            protocol.Head
					Record          []byte
					ExecutionHeader *types.Header
				}{heads[h], [][]byte{nil, raw1, raw2}[h], []*types.Header{nil, &firstEL, &el}[h]})
			})
			prior := http.DefaultClient
			http.DefaultClient = &http.Client{Transport: committedTransport{handler}}
			defer func() { http.DefaultClient = prior }()
			src := commitSource{capacity: limits, url: "http://committed.test", schedule: v1Schedule}
			const duration = time.Second
			check(t, collectWhileCurrent(ctx, archive, src, duration, heads[0], target, heads[0], b.probe))
			list, err := archive.List(0)
			check(t, err)
			if !readSecond || len(list.IDs) != 1 {
				t.Fatal("did not read H2 and seal exactly one batch", readSecond, list)
			}
			p, err := archive.Get(list.IDs[0])
			check(t, err)
			want := uint64(1)
			if reason == "backlog" {
				want = 2
			}
			if p.Manifest.EndHeight != want || limits.paused != (reason != "backlog") || p.FinalizationStartedAt.Before(p.CollectionStartedAt.Add(duration)) {
				t.Fatalf("sealed H%d, want H%d at the original deadline, disk paused=%t", p.Manifest.EndHeight, want, limits.paused)
			}
		})
	}
}

func TestCapacityAndGenesis(t *testing.T) {
	live := preparedapi.NewLive(nil)
	c := Capacity{dir: t.TempDir(), MinFreeBytes: ^uint64(0), MaxPendingBatches: 2, live: live}
	if c.space() || !live.Health().DiskPaused {
		t.Fatal("high watermark allowed collection")
	}
	c.MinFreeBytes = 1
	if !c.space() || live.Health().Checked.IsZero() {
		t.Fatal("free disk did not resume")
	}
	last := live.Health().Checked
	c.MinFreeBytes = 0 // The standalone Builder defaults to a zero watermark.
	c.dir = filepath.Join(c.dir, "missing")
	if c.space() || !live.Health().DiskPaused || live.Health().Checked != last {
		t.Fatal("failed disk check must pause collection and preserve the last successful check")
	}
	cursor := preparedapi.Start(common.Hash{1}, da.SettlementTarget{}, preparedapi.Anchor{})
	prev := preparedapi.Boundary{H: 20}
	if e := live.Extend(cursor, []preparedapi.Ref{{End: prev}, {Parent: prev, End: preparedapi.Boundary{H: 50}}}, time.Now().Add(time.Minute)); e != nil {
		t.Fatal(e)
	}
	c.dir = t.TempDir()
	if c.canStart() {
		t.Fatal("only the original active collection may finish at capacity")
	}
	if !live.Health().BacklogPaused || live.Health().Ready {
		t.Fatal(live.Health())
	}
	cursor.Version, _ = live.Resume(cursor)
	cursor.After = prev
	live.Progress(cursor)
	if !c.canStart() || live.Health().BacklogPaused || live.Pending() != 1 {
		t.Fatal(live.Health())
	}
	t.Chdir("../..")
	img, e := genesis.BuildApproved("spec/genesis", "contracts/out")
	if e != nil {
		t.Fatal(e)
	}
	g := img.Commitments
	h := protocol.Head{E: img.Execution.Number, Time: img.Execution.Timestamp, BlockID: g.GenesisBlockID, ConsensusRoot: g.ConsensusStateRoot, ExecutionRoot: g.ExecutionStateRoot, ExecutionHash: g.ExecutionBlockHash}
	for _, wrong := range []bool{false, true} {
		head := h
		if wrong {
			head.Time++
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(struct{ Head protocol.Head }{head})
		}))
		src := commitSource{url: srv.URL}
		err := src.verifyGenesis(t.Context(), img)
		srv.Close()
		if (err != nil) != wrong {
			t.Fatal(err)
		}
		if src.verifyGenesis(t.Context(), img) == nil {
			t.Fatal("unreachable Genesis accepted")
		}
	}
}

func TestCursorProbe(t *testing.T) {
	a, e := da.OpenArchive(t.TempDir(), false)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = a.Close() }()
	genesis := protocol.Head{BlockID: common.Hash{3}, E: 17, Time: 99}
	var offline atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/committed/0" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(struct{ Head protocol.Head }{genesis})
	}))
	defer server.Close()
	start := preparedapi.Start(common.Hash{7}, da.SettlementTarget{Instance: common.Hash{2}}, preparedapi.Project(common.Hash{}, genesis))
	var failure error
	live := preparedapi.NewLive(a)
	b := buildCursor{live: live, archive: a, installed: commitSource{url: server.URL}.installedHead, schedule: v1Schedule, route: func(context.Context) (preparedapi.Cursor, protocol.Head, error) { return start, genesis, failure }}
	ctx := t.Context()
	if e = b.refresh(ctx); e != nil {
		t.Fatal(e)
	}
	for _, outage := range []string{"route", "installed"} {
		old := b.start
		if _, _, e = b.probe(ctx); e != nil {
			t.Fatal(e)
		}
		if p, e := live.Selected(ctx, old); e != nil || len(p.Batches) != 0 || p.Prepared != start.After {
			t.Fatal("idle", p, e)
		}
		if outage == "route" {
			failure = context.DeadlineExceeded
		} else {
			offline.Store(true)
		}
		if target, _, e := b.probe(ctx); e != nil || target == start.Target {
			t.Fatal("continued collection", e)
		}
		if _, e = live.Selected(ctx, old); !errors.Is(e, preparedapi.ErrNotAvailable) {
			t.Fatal("stale view", e)
		}
		failure = nil
		offline.Store(false)
		if e = b.refresh(ctx); e != nil {
			t.Fatal(e)
		}
		if _, e = live.Selected(ctx, old); !errors.Is(e, preparedapi.ErrChanged) {
			t.Fatal("stale cursor", e)
		}
	}
}

func TestRetiredSourceRequiresArchive(t *testing.T) {
	t.Run("retired signature without a frozen batch", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusGone)
		}))
		defer server.Close()
		_, err := (commitSource{url: server.URL}).collection().next(t.Context(), 2)
		if !errors.Is(err, preparedapi.ErrHistoryGone) || !strings.Contains(err.Error(), "H2") || !strings.Contains(err.Error(), "Archive") {
			t.Fatal("missing signed source diagnosis", err)
		}
	})
}
