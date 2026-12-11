package dabuilder

import (
	"bufio"
	"compress/gzip"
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
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/internal/testarchive"

	"github.com/metisl2/metis/chainview"
	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	preparedapi "github.com/metisl2/metis/internal/prepared"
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
	v, err := jsonfile.Read[struct {
		BlockDomain common.Hash
		Manifest    da.BatchManifest
	}]("spec/testvectors/da/segment/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	domain := protocol.BlockIDDomain(v.BlockDomain)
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
	head := protocol.Head{H: 1, E: el.Number.Uint64(), Time: h.Time, BlockID: common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root), domain)), ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: el.Root}
	var contradiction atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/committed/1" {
			w.WriteHeader(503)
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
	src := commitSource{url: source.URL, domain: domain}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	// With no accepted record the collection must not impose a sealing deadline.
	emptyCtx, stopEmpty := context.WithCancel(t.Context())
	_, err = a.Collect(emptyCtx, rec.Open.Parent, da.SettlementTarget{Profile: common.Hash{4}}, domain, da.CollectionPolicy{Through: 2, MaxWait: time.Millisecond}, func(request context.Context, _ uint64) ([]byte, error) {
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
	p, err := a.Collect(ctx, rec.Open.Parent, da.SettlementTarget{Profile: common.Hash{4}}, domain, da.CollectionPolicy{Through: 2, MaxWait: 50 * time.Millisecond}, src.next)
	if err != nil || p.Manifest.EndHeight != 1 || p.FinalizationStartedAt.Before(p.CollectionStartedAt.Add(50*time.Millisecond)) {
		t.Fatal("missed independent deadline", p.Manifest.EndHeight, err)
	}

	for i, name := range []string{"wrong execution number", "wrong execution root", "missing execution header", "substituted execution header"} {
		t.Run(name, func(t *testing.T) {
			contradiction.Store(int32(i + 1))
			if _, _, err := src.read(ctx, 1); err == nil || preparedapi.TemporarilyUnavailable(err) != (i == 2) {
				t.Fatal("unexpected committed source error", err)
			}
		})
	}
	t.Run("installed source matches admin source", func(t *testing.T) {
		checkInstalledCollection(t, raw, rec.Open.Parent, domain, a, p)
	})
}

func checkInstalledCollection(t *testing.T, raw []byte, parent protocol.Head, domain protocol.BlockIDDomain, a *da.Archive, p da.Prepared) {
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
		local, err := offline.Collect(t.Context(), parent, da.SettlementTarget{Profile: common.Hash{4}},
			domain, da.CollectionPolicy{Through: p.Manifest.EndHeight, MaxWait: 50 * time.Millisecond}, fromDisk)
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
	profile, accepted := da.SettlementTarget{Profile: common.Hash{1}}, protocol.Head{H: 3}
	changed := errors.New("changed")
	for _, fatal := range []bool{false, true} {
		ctx, stop := context.WithCancelCause(t.Context())
		watched, ticks := make(chan struct{}), make(chan time.Time, 3)
		for range 3 {
			ticks <- time.Time{}
		}
		attempt := 0
		bad := errors.New("invalid route identity")
		go watchParent(ctx, stop, watched, changed, profile, accepted, func(context.Context) (da.SettlementTarget, protocol.Head, error) {
			attempt++
			switch attempt {
			case 1:
				return da.SettlementTarget{}, protocol.Head{}, rpc.HTTPError{StatusCode: http.StatusServiceUnavailable}
			case 2:
				return profile, accepted, nil
			default:
				if fatal {
					return da.SettlementTarget{}, protocol.Head{}, bad
				}
				return profile, protocol.Head{H: 4}, nil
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
	v, err := jsonfile.Read[struct {
		BlockDomain common.Hash
		Manifest    da.BatchManifest
	}]("spec/testvectors/da/segment/manifest.json")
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
	prepared, err := store.Collect(t.Context(), rec.Open.Parent, da.SettlementTarget{Profile: common.Hash{4}}, protocol.BlockIDDomain(v.BlockDomain), da.CollectionPolicy{Through: 1, MaxWait: time.Minute}, func(context.Context, uint64) ([]byte, error) { return raw, nil })
	if err != nil {
		t.Fatal(err)
	}
	other := da.SettlementTarget{Instance: common.Hash{5}, Profile: common.Hash{6}}
	probe := func(context.Context, uint64) ([]byte, error) { return raw, nil }
	policy := da.CollectionPolicy{Through: 1, MaxWait: time.Second, ReadInstalled: probe}
	reused, err := store.Collect(t.Context(), rec.Open.Parent, other, protocol.BlockIDDomain(v.BlockDomain), policy, func(context.Context, uint64) ([]byte, error) {
		t.Fatal("should not collect input again when the frozen carrier can be reused")
		return nil, nil
	})
	if err != nil || reused.ID != prepared.ID {
		t.Fatal("new target could not reuse the frozen batch", err)
	}
	_, oldOpenings, err := rangeOpenings(store, prepared, instance)
	if err != nil {
		t.Fatal(err)
	}
	_, otherOpenings, err := rangeOpenings(store, reused, other.Instance)
	if err != nil || oldOpenings[0].Z == otherOpenings[0].Z {
		t.Fatal("settlement targets shared an opening challenge", err)
	}
	// A different parent has one durable, unsealed record when the source goes away.
	file, err := os.Open("spec/testvectors/requests/TestRejectedKeyRevealReplay.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	zipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = zipped.Close() }()
	var history struct {
		Steps []struct{ Record hexutil.Bytes }
	}
	if err := json.NewDecoder(zipped).Decode(&history); err != nil {
		t.Fatal(err)
	}
	second, err := protocol.DecodeRecord(history.Steps[1].Record)
	if err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("collection interrupted")
	_, err = store.Collect(t.Context(), second.Open.Parent, other, protocol.BlockIDDomain(v.BlockDomain), da.CollectionPolicy{Through: 3, MaxWait: time.Second}, func(_ context.Context, h uint64) ([]byte, error) {
		if h == 2 {
			return history.Steps[1].Record, nil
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
	if err = Run(t.Context(), dir, genesis, src.URL, route, "127.0.0.1:0", "", time.Minute, &listener); err == nil || !strings.Contains(err.Error(), "unexpected settlement deployment") || listener.Len() != 0 {
		t.Fatal("served an archive belonging to another deployment", err)
	}
	writeRoute(network.Instance)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, w := io.Pipe()
	defer func() { _ = r.Close() }()
	done := make(chan error, 1)
	go func() {
		err := Run(ctx, dir, genesis, src.URL, route, "127.0.0.1:0", "", time.Minute, w)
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
	reopened, err := da.OpenArchive(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if got, err = reopened.Get(id); err != nil || got.Manifest.LastBlockID != prepared.Manifest.LastBlockID {
		t.Fatal("frozen batch changed after shutdown", got.Manifest, err)
	}
}
