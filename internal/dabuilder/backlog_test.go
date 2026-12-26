package dabuilder

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/protocol"
)

// Opt in to real compression, KZG, durable writes and reconstruction.
func TestPreparedBacklog(t *testing.T) {
	if os.Getenv("METIS_DA_BACKLOG") == "" {
		t.Skip("set METIS_DA_BACKLOG=1 for 1000 frozen Batches")
	}
	data, e := os.ReadFile("../../spec/testvectors/normal.ssz")
	if e != nil {
		t.Fatal(e)
	}
	base, e := protocol.DecodeRecord(data)
	if e != nil {
		t.Fatal(e)
	}
	v1Schedule, e := protocol.NewSchedule(protocol.ProtocolV1, 0, nil)
	if e != nil {
		t.Fatal(e)
	}
	heads := []protocol.Head{base.Open.Parent}
	a, e := da.OpenArchive(t.TempDir(), false)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = a.Close() }()
	installed := func(_ context.Context, h uint64) (protocol.Head, error) { return heads[h], nil }
	start := time.Now()

	var total uint64
	var queries, empty int
	live := prepared.NewLive(a)
	c := prepared.Start(base.Open.NetworkInstanceID, da.SettlementTarget{}, prepared.Project(common.Hash{}, heads[0]))
	b := buildCursor{archive: a, live: live, installed: installed, schedule: v1Schedule, route: func(context.Context) (prepared.Cursor, protocol.Head, error) { return c, heads[0], nil }}
	after := c
	var version string
	var minBytes, maxBytes uint64

	for i := range 1000 {
		r := *base
		h := uint64(i + 1)
		r.Open.Height, r.Header.Height = h, h
		r.Open.Parent, r.Header.ParentID = heads[i], heads[i].BlockID
		delta := uint64(i) * 10
		r.Open.OpenTime += delta
		r.Open.ExecutionTime += delta
		r.Open.BidDeadline += delta
		r.Open.SelectionDeadline += delta
		r.Selection.SignedTime += delta
		r.Selection.RevealDeadline += delta
		r.Decision.DecisionWindowStart += delta
		r.Header.ExecutionTime += delta
		r.Header.Time += delta
		end := testda.RecommitRecord(t, &r)
		heads = append(heads, protocol.Head{H: h, E: h, Time: r.Header.Time, BlockID: end, ConsensusRoot: r.Header.ConsensusRoot, ExecutionHash: r.Header.ExecutionHash})
		raw, e := protocol.MarshalSSZ(&r)
		if e != nil {
			t.Fatal(e)
		}
		p, e := a.Collect(t.Context(), heads[i], da.SettlementTarget{}, v1Schedule, da.CollectionPolicy{Opening: testda.PublishedOpening, Through: h, MaxWait: time.Minute, Compress: true}, func(context.Context, uint64) ([]byte, error) { return raw, nil })
		if e != nil {
			t.Fatal(i, e)
		}
		total += p.Manifest.EncodedLength
		if i == 0 || p.Manifest.EncodedLength < minBytes {
			minBytes = p.Manifest.EncodedLength
		}
		maxBytes = max(maxBytes, p.Manifest.EncodedLength)
		if e = b.refresh(t.Context()); e != nil || b.head != heads[i+1] || live.Pending() != i+1 {
			t.Fatal(i, e, b.head)
		}
		if i == 0 {
			version = b.start.Version
		}
		if b.start.Version != version {
			t.Fatal("generation changed on append")
		}
		if h%100 == 0 {
			for {
				page, e := live.Selected(t.Context(), after)
				if e != nil {
					t.Fatal(e)
				}
				queries++
				after = page.Cursor
				if len(page.Batches) == 0 {
					empty++
					break
				}
			}
			if after.After != prepared.End(b.head) {
				t.Fatal("BuildCursor and page disagree")
			}
		}
	}
	if queries != 30 || empty != 10 {
		t.Fatal(queries, empty)
	}
	t.Logf("page reads=%d empty=%d min=%d max=%d bytes=%d append=%s", queries, empty, minBytes, maxBytes, total, time.Since(start))
	b.live = prepared.NewLive(a)
	b.head = protocol.Head{}
	start = time.Now()
	if e = b.refresh(t.Context()); e != nil || b.head != heads[1000] || b.live.Pending() != 1000 {
		t.Fatal(e, b.head)
	}
	if _, e = b.live.Selected(t.Context(), after); !errors.Is(e, prepared.ErrChanged) {
		t.Fatal("restart accepted stale cursor", e)
	}
	t.Logf("rebuilt=%d elapsed=%s", b.live.Pending(), time.Since(start))
}
