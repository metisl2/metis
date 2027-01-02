package prepared

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

func TestSelectedChain(t *testing.T) {
	l := NewLive(nil)
	server := httptest.NewServer(http.HandlerFunc(l.serve))
	defer server.Close()
	remote := Remote(server.URL)
	ctx := t.Context()
	check := func(c Cursor, want error, ids ...byte) Page {
		t.Helper()
		p, e := l.Selected(ctx, c)
		q, f := remote.Selected(ctx, c)
		if !errors.Is(e, want) || !errors.Is(f, want) || !reflect.DeepEqual(p, q) || len(p.Batches) != len(ids) {
			t.Fatal(p, q, e, f)
		}
		for i, id := range ids {
			if p.Batches[i].ID != (common.Hash{id}) {
				t.Fatal(p)
			}
		}
		return p
	}
	h := protocol.Head{H: 100, E: 90, Time: 123, BlockID: common.Hash{1}, ConsensusRoot: common.Hash{2}, ExecutionHash: common.Hash{3}, ExecutionRoot: common.Hash{4}}
	c := Start(common.Hash{1}, da.SettlementTarget{Instance: common.Hash{1}}, Project(common.Hash{1}, h))
	h.Time = 0
	if Project(common.Hash{1}, h) != c.Anchor {
		t.Fatal("L1 lacks Time")
	}
	check(c, ErrNotAvailable)
	extend := func(c Cursor, refs ...Ref) {
		t.Helper()
		if e := l.Extend(c, refs, time.Now().Add(time.Minute)); e != nil {
			t.Fatal(e)
		}
	}
	extend(c)
	first := check(c, nil).Cursor
	a := Ref{common.Hash{1}, c.After, Boundary{120, common.Hash{2}}}
	b := Ref{common.Hash{2}, a.End, Boundary{140, common.Hash{3}}}
	extend(first, a)
	next := check(first, nil, 1).Cursor
	extend(first, b)
	tail := check(next, nil, 2).Cursor
	check(tail, nil)
	wrong := next
	wrong.After.BlockID[0]++
	check(wrong, ErrChanged)
	for _, tc := range []struct {
		name   string
		change func(*Cursor)
	}{
		{"AcceptedID", func(c *Cursor) { c.Anchor.AcceptedID[0]++ }},
		{"height", func(c *Cursor) { c.Anchor.H++; c.After.H++ }},
		{"execution number", func(c *Cursor) { c.Anchor.E++ }},
		{"BlockID", func(c *Cursor) { c.Anchor.BlockID[0]++; c.After.BlockID[0]++ }},
		{"consensus root", func(c *Cursor) { c.Anchor.ConsensusRoot[0]++ }},
		{"execution hash", func(c *Cursor) { c.Anchor.ExecutionHash[0]++ }},
		{"execution root", func(c *Cursor) { c.Anchor.ExecutionRoot[0]++ }},
	} {
		bad := c
		tc.change(&bad)
		t.Log(tc.name)
		check(bad, ErrChanged)
	}
	d := c
	d.Anchor.H = 110
	d.Anchor.AcceptedID[0]++
	d.After.H = 110
	x := Ref{common.Hash{3}, d.After, Boundary{130, common.Hash{4}}}
	y := Ref{common.Hash{4}, x.End, Boundary{150, common.Hash{5}}}
	extend(d, x, y)
	check(d, nil, 3, 4)
	check(next, ErrChanged)
	extend(c, a, b)
	check(c, nil, 1, 2)
	check(next, ErrChanged)
	extend(c, a)
	check(tail, ErrChanged)
	l.Invalidate()
	if e := l.Extend(first, nil, time.Now().Add(time.Minute)); !errors.Is(e, ErrChanged) {
		t.Fatal("late probe")
	}
	check(c, ErrNotAvailable)
	if e := l.Extend(c, nil, time.Now().Add(-time.Second)); e != nil {
		t.Fatal(e)
	}
	check(c, ErrNotAvailable)
}

func TestSelectedBacklog(t *testing.T) {
	live := NewLive(nil)
	c := Start(common.Hash{1}, da.SettlementTarget{}, Anchor{E: 77})
	until := time.Now().Add(time.Minute)
	cursor := c
	for i := 1; i <= 1000; i++ {
		hash := common.Hash{byte(i >> 8), byte(i)}
		r := Ref{hash, cursor.After, Boundary{uint64(i * 2), hash}}
		if err := live.Extend(c, []Ref{r}, until); err != nil {
			t.Fatal(err)
		}
		c.Version, _ = live.Resume(c)
		cursor.Version = c.Version
		if i%100 == 0 {
			for {
				page, e := live.Selected(t.Context(), cursor)
				if e != nil || len(page.Batches) > 64 {
					t.Fatal(e)
				}
				cursor = page.Cursor
				if len(page.Batches) == 0 {
					break
				}
			}
			if cursor.After != r.End {
				t.Fatal(cursor)
			}
			live.Progress(cursor)
			if live.Pending() != 0 {
				t.Fatal("backlog")
			}
		}
	}
	select {
	case <-live.Wake():
	default:
		t.Fatal("missed wake")
	}
	select {
	case <-live.Wake():
		t.Fatal("unmerged wakes")
	default:
	}
	live.Progress(Cursor{})
	if live.Pending() != 1000 {
		t.Fatal(live.Pending())
	}
}

func serveSelected(t *testing.T, live *Live, a *da.Archive) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	stop, shutdown := context.WithCancel(t.Context())
	t.Cleanup(shutdown)
	rd, wr := io.Pipe()
	defer func() { _ = rd.Close() }()
	done := make(chan error, 1)
	go func() {
		err := ServeOnline(stop, a, "127.0.0.1:0", "", wr, live)
		_ = wr.CloseWithError(err)
		done <- err
	}()
	addr, err := bufio.NewReader(rd).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(addr), shutdown, done
}

func TestBuilderCollectionStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
	}{
		{"untimed", 0},
		{"timed", 17 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkBuilderCollectionStatus(t, tc.wait)
		})
	}
}

func checkBuilderCollectionStatus(t *testing.T, wait time.Duration) {
	t.Helper()
	raw, err := os.ReadFile("../../spec/testvectors/normal.ssz")
	if err != nil {
		t.Fatal(err)
	}
	r, err := protocol.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	a, err := da.OpenArchive(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	addr, shutdown, done := serveSelected(t, NewLive(a), a)
	defer func() {
		shutdown()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	type collection struct {
		StartHeight, EndHeight uint64
		CollectionStartedAt    time.Time
		Deadline               json.RawMessage
	}
	status := func() *collection {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		body, err := ReadObject(ctx, "http://"+addr+"/builder/status", 4096)
		var got struct {
			API        string
			Collection *collection
		}
		if err != nil || json.Unmarshal(body, &got) != nil || got.API != "Running" {
			t.Fatal("builder status", string(body), err)
		}
		return got.Collection
	}
	schedule, err := protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	policy := da.CollectionPolicy{Opening: testda.PublishedOpening, Through: 2, MaxWait: wait}
	var first time.Time
	p, err := a.Collect(t.Context(), r.Open.Parent, da.SettlementTarget{}, schedule, policy, func(_ context.Context, h uint64) ([]byte, error) {
		s := status()
		if h == 1 {
			if s != nil {
				t.Fatal("idle collection started a timer", s)
			}
			return raw, nil
		}
		if s == nil || s.StartHeight != 1 || s.EndHeight != 1 {
			t.Fatal("missing H1 collection while waiting for H2", s)
		}
		first = s.CollectionStartedAt
		if wait == 0 {
			if s.Deadline != nil {
				t.Fatalf("untimed status must omit Deadline, got %s", s.Deadline)
			}
		} else {
			var deadline time.Time
			if err := json.Unmarshal(s.Deadline, &deadline); err != nil || !deadline.Equal(first.Add(wait)) {
				t.Fatalf("wrong H1 deadline %s: %v", s.Deadline, err)
			}
		}
		return nil, nil
	})
	if err != nil || first.IsZero() || !p.CollectionStartedAt.Equal(first) || status() != nil {
		t.Fatal("expected H1 to leave active status at handoff", err)
	}
}

type blobReader struct {
	hashes []common.Hash
	second kzg4844.Blob
	err    error
}

func (s *blobReader) Get(id common.Hash) (da.Prepared, error) {
	return da.Prepared{ID: id, BlobVersionedHashes: s.hashes}, nil
}

func (s *blobReader) Blob(_ common.Hash, index uint32) (kzg4844.Blob, error) {
	if index == 1 {
		return s.second, s.err
	}
	return kzg4844.Blob{}, nil
}

func TestSelectedBlobPosition(t *testing.T) {
	second := kzg4844.Blob{31: 1}
	hashes, err := da.BlobHashes([]kzg4844.Blob{{}, second})
	if err != nil {
		t.Fatal(err)
	}
	id := common.Hash{8}
	for _, tc := range []struct {
		name       string
		blob       kzg4844.Blob
		read, want error
	}{
		{"valid", second, nil, nil},
		{"missing", kzg4844.Blob{}, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF},
		{"invalid field", kzg4844.Blob{0xff}, nil, da.ErrBlobMismatch},
		{"wrong hash", kzg4844.Blob{}, nil, da.ErrBlobMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := NewLive(&blobReader{hashes, tc.blob, tc.read})
			raw, err := live.BlobBytes(t.Context(), id, 1)
			if tc.want == nil {
				if err != nil || !bytes.Equal(raw, second[:]) {
					t.Fatal("wrong second blob", err)
				}
				return
			}
			position, ok := errors.AsType[*da.BlobError](err)
			if !ok || position.Index != 1 || !errors.Is(err, ErrNotAvailable) || !errors.Is(err, tc.want) ||
				errors.Is(err, da.ErrBlobMismatch) != (tc.read == nil) {
				t.Errorf("second blob: %v", err)
			}
			addr, shutdown, done := serveSelected(t, live, nil)
			defer func() {
				shutdown()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/batches/"+id.Hex()+"/blobs/1", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusNotFound || !bytes.Contains(body, []byte("blob 1:")) || bytes.Contains(body, []byte("blob 0:")) {
				t.Fatalf("status %d: %s, %v", resp.StatusCode, body, err)
			}
		})
	}
}

// A slow reader owns the frozen bytes until ServeOnline finishes draining.
type heldManifest struct {
	started, release chan struct{}
}

func (s heldManifest) Get(id common.Hash) (da.Prepared, error) {
	close(s.started)
	<-s.release
	return da.Prepared{ID: id}, nil
}
func (heldManifest) Blob(common.Hash, uint32) (kzg4844.Blob, error) {
	return kzg4844.Blob{}, ErrNotAvailable
}

func TestDrainSelectedReader(t *testing.T) {
	store := heldManifest{make(chan struct{}), make(chan struct{})}
	live := NewLive(store)
	live.ExpectPublisher()
	live.PublisherRunning()
	c := Start(common.Hash{1}, da.SettlementTarget{}, Anchor{})
	if err := live.Extend(c, nil, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	addr, shutdown, done := serveSelected(t, live, nil)
	if h := live.Health(); !h.Ready || h.API != "Running" || h.Publisher != "Running" {
		t.Fatal(h)
	}
	live.Capacity(0, 1, time.Time{}, true, 1)
	if h := live.Health(); h.Ready || h.State != "Ready" || !h.DiskPaused {
		t.Fatal(h)
	}
	if _, err := live.Selected(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	live.Capacity(2, 1, time.Now(), false, 1)
	if !live.Health().Ready {
		t.Fatal("resume")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	id := common.Hash{9}
	result := make(chan error, 1)
	go func() {
		p, e := Remote("http://"+addr).Manifest(ctx, id)
		if p.ID != id && e == nil {
			e = errors.New("lost manifest")
		}
		result <- e
	}()
	select {
	case <-store.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	shutdown()
	// Wait for the listener to close while the first handler is still blocked.
	for ctx.Err() == nil {
		conn, e := new(net.Dialer).DialContext(ctx, "tcp", addr)
		if e != nil {
			break
		}
		_ = conn.Close()
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-done:
		close(store.release)
		t.Fatal("returned before reader completed", err)
	default:
	}
	close(store.release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
