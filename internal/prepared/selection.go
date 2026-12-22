package prepared

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/metisl2/metis/internal/settlementview"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/protocol"
)

type Anchor struct {
	AcceptedID                                           common.Hash
	H, E                                                 uint64
	BlockID, ConsensusRoot, ExecutionHash, ExecutionRoot common.Hash
}

func Project(id common.Hash, h protocol.Head) Anchor {
	return FromSettlement(id, h.BlockAnchor())
}

func FromSettlement(id common.Hash, h protocol.BlockAnchor) Anchor {
	return Anchor{id, h.H, h.E, h.BlockID, h.ConsensusRoot, h.ExecutionHash, h.ExecutionRoot}
}

type Boundary struct {
	H       uint64
	BlockID common.Hash
}

func End(h protocol.Head) Boundary { return Boundary{h.H, h.BlockID} }

type Cursor struct {
	Network common.Hash
	Target  da.SettlementTarget
	Anchor  Anchor
	Version string
	After   Boundary
}

func Start(network common.Hash, target da.SettlementTarget, anchor Anchor) Cursor {
	return Cursor{Network: network, Target: target, Anchor: anchor, After: Boundary{anchor.H, anchor.BlockID}}
}

type Ref struct {
	ID          common.Hash
	Parent, End Boundary
}

func Reference(p da.Prepared) Ref {
	m := p.Manifest
	return Ref{p.ID, Boundary{m.StartHeight - 1, m.ParentBlockID}, Boundary{m.EndHeight, m.LastBlockID}}
}

type Page struct {
	Cursor   Cursor
	Prepared Boundary
	Batches  []Ref
	More     bool
}

var ErrChanged = errors.New("selected chain changed")
var ErrCursor = errors.New("invalid selected cursor")

type Source interface {
	Selected(context.Context, Cursor) (Page, error)
	Manifest(context.Context, common.Hash) (da.Prepared, error)
	BlobBytes(context.Context, common.Hash, int) ([]byte, error)
}

type Remote string

func (r Remote) batch(id common.Hash) string {
	return strings.TrimRight(string(r), "/") + "/batches/" + id.Hex()
}

func (r Remote) Manifest(ctx context.Context, id common.Hash) (da.Prepared, error) {
	var p da.Prepared
	b, err := ReadObject(ctx, r.batch(id), da.MaxBatchBytes)
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	return p, err
}

func (r Remote) BlobBytes(ctx context.Context, id common.Hash, i int) ([]byte, error) {
	return ReadObject(ctx, fmt.Sprintf("%s/blobs/%d", r.batch(id), i), len(kzg4844.Blob{}))
}

func (r Remote) Selected(ctx context.Context, c Cursor) (Page, error) {
	var p Page
	q, err := json.Marshal(c)
	if err != nil {
		return p, err
	}
	b, err := ReadObject(ctx, strings.TrimRight(string(r), "/")+"/batches/selected?cursor="+url.QueryEscape(string(q)), 1<<16)
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	return p, err
}

// FrozenReader exposes no Archive writes or lifecycle operations.
type FrozenReader interface {
	Get(common.Hash) (da.Prepared, error)
	Blob(common.Hash, uint32) (kzg4844.Blob, error)
}

// Live has a single Builder writer. A generation survives tail appends only.
type Live struct {
	health    Health
	archive   FrozenReader
	mu        sync.RWMutex
	start     Cursor
	refs      []Ref
	expires   time.Time
	wake      chan struct{}
	published int
}

func NewLive(a FrozenReader) *Live {
	return &Live{health: Health{State: "Initializing", API: "Starting", Publisher: "Standalone"}, archive: a, wake: make(chan struct{}, 1)}
}

func (l *Live) Wake() <-chan struct{} { return l.wake }
func (l *Live) Invalidate() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.health.State = "Unavailable"
	l.expires = time.Time{}
	l.refs = nil
	l.start = Cursor{}
	l.published = 0
}

func (l *Live) Resume(c Cursor) (string, int) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	c.Version = l.start.Version
	if c != l.start || !time.Now().Before(l.expires) {
		return "", 0
	}
	return c.Version, len(l.refs)
}

func (l *Live) Extend(c Cursor, refs []Ref, until time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	fresh := c.Version == ""
	if l.health.Stopped != "" {
		return ErrNotAvailable
	}
	if fresh {
		c.Version = rand.Text()
		l.start = c
		l.refs = nil
		l.published = 0
	} else if c != l.start || !time.Now().Before(l.expires) {
		return ErrChanged
	}
	l.refs = append(l.refs, refs...)
	l.health.State = "Ready"
	l.expires = until
	if fresh || len(refs) > 0 {
		select {
		case l.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (l *Live) index(b Boundary) int {
	if b == l.start.After {
		return 0
	}
	i := sort.Search(len(l.refs), func(i int) bool { return l.refs[i].End.H >= b.H })
	if i == len(l.refs) || l.refs[i].End != b {
		return -1
	}
	return i + 1
}

func (l *Live) Progress(c Cursor) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.published = 0
	if c.Version == l.start.Version {
		l.published = max(0, l.index(c.After))
	}
}

func (l *Live) Pending() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.refs) - l.published
}

func (l *Live) Selected(ctx context.Context, c Cursor) (Page, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if ctx.Err() != nil {
		return Page{}, ctx.Err()
	}
	if !time.Now().Before(l.expires) {
		return Page{}, ErrNotAvailable
	}
	start := Start(c.Network, c.Target, c.Anchor)
	if c.Network == (common.Hash{}) || c.Version == "" && c.After != start.After {
		return Page{}, ErrCursor
	}
	if c.Version == "" {
		c.Version = l.start.Version
	}
	start.Version = c.Version
	i := l.index(c.After)
	if start != l.start || i < 0 {
		return Page{}, ErrChanged
	}
	end := min(i+da.MaxPreparedPage, len(l.refs))
	p := Page{Cursor: c, Prepared: start.After, More: end < len(l.refs), Batches: append([]Ref{}, l.refs[i:end]...)}
	if end > 0 {
		p.Cursor.After = l.refs[end-1].End
	}
	if len(l.refs) > 0 {
		p.Prepared = l.refs[len(l.refs)-1].End
	}
	return p, nil
}

func (l *Live) Manifest(ctx context.Context, id common.Hash) (da.Prepared, error) {
	if ctx.Err() != nil {
		return da.Prepared{}, ctx.Err()
	}
	p, e := l.archive.Get(id)
	if e != nil {
		l.failed(id)
		return da.Prepared{}, errors.Join(ErrNotAvailable, e)
	}
	return p, nil
}

func (l *Live) BlobBytes(ctx context.Context, id common.Hash, i int) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	p, err := l.Manifest(ctx, id)
	if err != nil {
		return nil, err
	}
	if i < 0 || i >= len(p.BlobVersionedHashes) {
		return nil, ErrNotAvailable
	}
	b, err := l.archive.Blob(id, uint32(i)) // #nosec G115 -- bounded by the frozen hash list.
	if err == nil {
		hashes, e := da.BlobHashes([]kzg4844.Blob{b})
		err = e
		if err == nil && hashes[0] != p.BlobVersionedHashes[i] {
			err = &da.BlobError{Index: i, Err: da.ErrBlobMismatch}
		}
	}
	if err != nil {
		l.failed(id)
		return nil, errors.Join(ErrNotAvailable, err)
	}
	return b[:], nil
}

func (l *Live) failed(id common.Hash) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.refs {
		if r.ID == id {
			l.expires = time.Time{}
			return
		}
	}
}

func (l *Live) serve(w http.ResponseWriter, r *http.Request) {
	var c Cursor
	if json.Unmarshal([]byte(r.URL.Query().Get("cursor")), &c) != nil {
		http.Error(w, ErrCursor.Error(), 400)
		return
	}
	p, e := l.Selected(r.Context(), c)
	switch {
	case e == nil:
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(p)
	case errors.Is(e, ErrChanged):
		http.Error(w, e.Error(), http.StatusConflict)
	case errors.Is(e, ErrCursor):
		http.Error(w, e.Error(), 400)
	default:
		http.Error(w, e.Error(), http.StatusServiceUnavailable)
	}
}

// Health is also exposed by the standalone Builder, which has no trusted
// feedback about publication and therefore cannot report a pending count.
type Health struct {
	State                   string
	Ready                   bool
	API, Publisher          string
	Stopped                 string `json:",omitempty"`
	FreeBytes, MinFreeBytes uint64
	Checked                 time.Time
	DiskPaused              bool
	MaxPendingBatches       int
	Pending                 *int
	BacklogPaused           bool
}

func (l *Live) Capacity(free, minBytes uint64, last time.Time, paused bool, limit int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.health.FreeBytes = free
	l.health.MinFreeBytes = minBytes
	l.health.Checked = last
	l.health.DiskPaused = paused
	l.health.MaxPendingBatches = limit
}

func (l *Live) Health() Health {
	l.mu.RLock()
	defer l.mu.RUnlock()
	h := l.health
	if h.State == "Ready" && !time.Now().Before(l.expires) {
		h.State = "Unavailable"
	}
	if h.MaxPendingBatches > 0 && h.State == "Ready" {
		pending := len(l.refs) - l.published
		h.Pending = &pending
		h.BacklogPaused = pending >= h.MaxPendingBatches
	}
	h.Ready = h.State == "Ready" && !h.DiskPaused && !h.BacklogPaused && h.API == "Running" && (h.Publisher == "Standalone" || h.Publisher == "Running") && h.Stopped == ""
	return h
}

func (l *Live) Rebuild() {
	l.Invalidate()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.health.State = "Rebuilding"
}

func (l *Live) ExpectPublisher()  { l.mu.Lock(); defer l.mu.Unlock(); l.health.Publisher = "Starting" }
func (l *Live) PublisherRunning() { l.mu.Lock(); defer l.mu.Unlock(); l.health.Publisher = "Running" }
func (l *Live) apiRunning()       { l.mu.Lock(); defer l.mu.Unlock(); l.health.API = "Running" }

// Latch the first exit before errgroup cancels the other workers.
func (l *Live) Stop(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.health.Stopped == "" {
		l.health.Stopped = name
	}
	if name == "API" {
		l.health.API = "Stopped"
	}
	if name == "Publisher" {
		l.health.Publisher = "Stopped"
	}
	l.health.State = "Unavailable"
	l.expires = time.Time{}
}

func Target(c settlementview.View) da.SettlementTarget {
	return da.SettlementTarget{ChainID: c.ChainID, GenesisHash: c.GenesisHash, Address: c.Address, Instance: c.Instance}
}
