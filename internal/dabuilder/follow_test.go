package dabuilder

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	preparedapi "github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/node"
	"github.com/metisl2/metis/protocol"
)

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
	if _, err := (commitSource{url: server.URL}).next(t.Context(), 0); err != nil || calls.Load() != 2 {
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
	testarchive.Extract(t, "spec/testvectors/normal-history.tar.gz", dir, "1.header.rlp")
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
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/committed/0" && r.URL.Query().Get("form") == "opening" {
			o, e := testda.PublishedOpening(r.Context(), rec.Open.Parent)
			if e != nil {
				t.Error(e)
			}
			_ = json.NewEncoder(w).Encode(struct {
				Head    protocol.Head
				Opening genesis.PublishedOpening
			}{rec.Open.Parent, o})
			return
		}
		if r.URL.Path != "/committed/1" {
			http.NotFound(w, r)
			return
		}
		entry := struct {
			Head            protocol.Head
			Record          []byte
			ExecutionHeader *types.Header
		}{head, raw, &el}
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
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	t.Run("uncommitted tail allows a shorter batch", func(t *testing.T) {
		check, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		if tail, _, err := src.wait(check, 2, true); err != nil || tail != (protocol.Head{}) {
			t.Fatal("waited for an uncommitted tail", tail, err)
		}
	})
	// With no accepted record the collection must not impose a sealing deadline.
	emptyCtx, stopEmpty := context.WithCancel(t.Context())
	_, err = a.Collect(emptyCtx, rec.Open.Parent, da.SettlementTarget{Instance: common.Hash{4}}, schedule, da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 2, MaxWait: time.Millisecond}, func(request context.Context, _ uint64) ([]byte, error) {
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
	p, err := a.Collect(ctx, rec.Open.Parent, da.SettlementTarget{Instance: common.Hash{4}}, schedule, da.CollectionPolicy{Opening: src.opening, Anchor: src.anchor, Through: 2, MaxWait: 50 * time.Millisecond}, src.next)
	if err != nil || p.Manifest.EndHeight != 1 || p.FinalizationStartedAt.Before(p.CollectionStartedAt.Add(50*time.Millisecond)) {
		t.Fatal("missed independent deadline", p.Manifest.EndHeight, err)
	}

	t.Run("new target after source signature retirement", func(t *testing.T) {
		var probes atomic.Int32
		headers := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/committed/1" || r.URL.Query().Get("form") != "header" {
				t.Errorf("requested retired material: %s", r.URL)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if probes.Add(1) == 1 {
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
		target, parent := da.SettlementTarget{Instance: common.Hash{5}}, rec.Open.Parent
		route := func(context.Context) (da.SettlementTarget, protocol.Head, error) { return target, parent, nil }
		if err := collectWhileCurrent(ctx, a, commitSource{url: headers.URL, schedule: schedule}, time.Minute, parent, target, parent, route); err != nil {
			t.Fatal(err)
		}
		installed := func(h uint64) (protocol.Head, error) { return [2]protocol.Head{parent, head}[h], nil }
		var reused da.Prepared
		end, err := a.WalkCovered(parent, target, schedule, installed, func(batch da.Prepared, _ protocol.Head) { reused = batch })
		if err != nil || end != head || reused.ID != p.ID || !reused.PreparedAt.Equal(p.PreparedAt) {
			t.Fatal("missing original frozen batch on second route", end, err)
		}
	})

	for i, name := range []string{"wrong execution number", "wrong execution root", "missing execution header", "substituted execution header"} {
		t.Run(name, func(t *testing.T) {
			contradiction.Store(int32(i + 1))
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
	if err := node.WithOfflineRecords(destination, img, func(records node.OfflineRecords) error {
		fromDisk := func(_ context.Context, h uint64) ([]byte, error) {
			return records.InstalledRecord(h)
		}
		local, err := offline.Collect(t.Context(), parent, da.SettlementTarget{Instance: common.Hash{4}},
			schedule, da.CollectionPolicy{Opening: records.PublishedOpening, Anchor: records.PublicationAnchor, Through: p.Manifest.EndHeight, MaxWait: 50 * time.Millisecond}, fromDisk)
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
		ctx, stop := context.WithCancelCause(t.Context())
		watched, ticks := make(chan struct{}), make(chan time.Time, 3)
		for range 3 {
			ticks <- time.Time{}
		}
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
		}, ticks)
		<-watched
		expected := changed
		if fatal {
			expected = bad
		}
		if !errors.Is(context.Cause(ctx), expected) || attempt != 3 {
			t.Fatal(context.Cause(ctx), attempt)
		}
		stop(nil)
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
	prepared, err := store.Collect(t.Context(), rec.Open.Parent, da.SettlementTarget{Instance: instance}, v1Schedule, da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return raw, nil })
	if err != nil {
		t.Fatal(err)
	}
	other := da.SettlementTarget{Instance: common.Hash{5}}
	probe := func(context.Context, uint64) ([]byte, error) { return raw, nil }
	policy := da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 1, MaxWait: time.Second, ReadInstalled: probe}
	reused, err := store.Collect(t.Context(), rec.Open.Parent, other, v1Schedule, policy, func(context.Context, uint64) ([]byte, error) {
		t.Fatal("should not collect input again when the frozen carrier can be reused")
		return nil, nil
	})
	if err != nil || reused.ID != prepared.ID {
		t.Fatal("new target could not reuse the frozen batch", err)
	}
	_, oldRecords, _, err := recoverPrepared(store, prepared, v1Schedule)
	if err != nil {
		t.Fatal(err)
	}
	_, otherRecords, _, err := recoverPrepared(store, reused, v1Schedule)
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
	_, err = store.Collect(t.Context(), second.Open.Parent, other, v1Schedule, da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 3, MaxWait: time.Second}, func(_ context.Context, h uint64) ([]byte, error) {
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
	testarchive.Extract(t, "spec/testvectors/normal-history.tar.gz", dir, "1.ssz", "2.ssz", "1.header.rlp")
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
	// The vector only ships the H1 execution header. Supply a synthetic
	// successor for the H2 admin response.
	el.ParentHash = el.Hash()
	el.Number.SetUint64(2)
	r2.Header.ExecutionHash = el.Hash()
	raw2, e = protocol.MarshalSSZ(r2)
	check(t, e)
	root, e := protocol.HashTreeRoot(&r2.Header)
	check(t, e)
	h2 := protocol.Head{H: 2, E: el.Number.Uint64(), Time: r2.Header.Time, BlockID: common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root))), ConsensusRoot: r2.Header.ConsensusRoot, ExecutionHash: el.Hash(), ExecutionRoot: el.Root}
	heads := []protocol.Head{r1.Open.Parent, r2.Open.Parent, h2}
	a, e := da.OpenArchive(t.TempDir(), false)
	check(t, e)
	defer func() { _ = a.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	live := preparedapi.NewLive(a)
	target := da.SettlementTarget{Instance: common.Hash{4}}
	start := preparedapi.Start(r1.Open.NetworkInstanceID, target, preparedapi.Project(common.Hash{}, heads[0]))
	b := buildCursor{archive: a, live: live, installed: func(ctx context.Context, h uint64) (protocol.Head, error) { return heads[h], nil }, schedule: v1Schedule, route: func(context.Context) (preparedapi.Cursor, protocol.Head, error) { return start, heads[0], nil }}
	_, e = a.Collect(ctx, heads[0], target, v1Schedule, da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return raw1, nil })
	check(t, e)
	check(t, b.refresh(ctx))
	page, e := live.Selected(ctx, start)
	check(t, e)
	for _, reason := range []string{"backlog", "disk"} {
		t.Run(reason, func(t *testing.T) {
			live.Progress(page.Cursor)
			limits := &Capacity{MinFreeBytes: 1, MaxPendingBatches: 1, live: live, dir: t.TempDir()}
			if !limits.canCollect(b.head, protocol.Head{}, time.Time{}) {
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
	head := protocol.Head{H: 50}
	if c.canCollect(head, protocol.Head{H: 20}, time.Now().Add(time.Minute)) || !c.canCollect(head, head, time.Now().Add(time.Minute)) || c.canCollect(head, protocol.Head{}, time.Time{}) {
		t.Fatal("only the original active collection may finish at capacity")
	}
	if !live.Health().BacklogPaused || live.Health().Ready {
		t.Fatal(live.Health())
	}
	cursor.Version, _ = live.Resume(cursor)
	cursor.After = prev
	live.Progress(cursor)
	if !c.canCollect(head, protocol.Head{}, time.Time{}) || live.Health().BacklogPaused || live.Pending() != 1 {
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
