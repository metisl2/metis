package l1sync

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb/pebble"

	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
)

const (
	daCursorKey    = "da:cursor"
	daWindowPrefix = "da:window:"
	daPrunePeriod  = time.Hour
)

type daCursor struct {
	Origin, Floor  l1Point
	PrefixAt       l1Point
	Prefix         *protocol.Head
	PrefixEvidence *daEvidence
	Tentative      []verifiedBatch
	Dependencies   []types.Log
}

func (c daCursor) head() *protocol.Head {
	if n := len(c.Tentative); n != 0 {
		return &c.Tentative[n-1].Head
	}
	return c.Prefix
}

type daWindow struct {
	From uint64
	End  l1Point
	Seen time.Time
	Logs []types.Log
}

type daScan struct {
	db      *pebble.Database
	cursor  daCursor
	windows []daWindow
	items   map[common.Hash]*batch
	pruneAt time.Time
}

func (scan *daScan) restore(r route) error {
	has, err := scan.db.Has([]byte(daCursorKey))
	if err != nil || !has {
		return err
	}
	raw, err := scan.db.Get([]byte(daCursorKey))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &scan.cursor); err != nil {
		return err
	}
	rows := scan.db.NewIterator([]byte(daWindowPrefix), nil)
	defer rows.Release()
	for rows.Next() {
		var window daWindow
		if err := json.Unmarshal(rows.Value(), &window); err != nil {
			return err
		}
		scan.windows = append(scan.windows, window)
	}
	if err := rows.Error(); err != nil {
		return err
	}
	return scan.rebuild(r)
}

func (scan *daScan) tip() l1Point {
	if n := len(scan.windows); n != 0 {
		return scan.windows[n-1].End
	}
	return scan.cursor.Floor
}

func (scan *daScan) rebuild(r route) error {
	scan.items = nil
	if err := scan.add(scan.cursor.Dependencies, r, scan.cursor.Origin.Number, scan.cursor.Floor.Number); err != nil {
		return err
	}
	for _, window := range scan.windows {
		if err := scan.add(window.Logs, r, window.From, window.End.Number); err != nil {
			return err
		}
	}
	return nil
}

func (scan *daScan) seed(finalized l1source.Anchor) error {
	if !zeroPoint(scan.cursor.Origin) {
		return nil
	}
	// The L1 anchor is the first block eligible for discovery, independently
	// of the L2 DA prefix. An empty index starts with no verified L2 records.
	return scan.save(daCursor{Origin: l1Point{finalized.Number, finalized.Execution}}, nil)
}

// rewind drops only windows outside the current common Safe chain. A partial
// surviving window is fetched again from the preceding durable boundary.
func (scan *daScan) rewind(ctx context.Context, r route, safe l1Point, refs ...*ethclient.Client) error {
	keep := len(scan.windows)
	for keep > 0 {
		end := scan.windows[keep-1].End
		if end.Number <= safe.Number {
			ok, err := canonicalOn(ctx, end, refs...)
			if err != nil && !errors.Is(err, ethereum.NotFound) {
				return err
			}
			if ok {
				break
			}
		}
		keep--
	}
	if keep == len(scan.windows) {
		return nil
	}
	if err := scan.save(scan.cursor, scan.windows[keep:]); err != nil {
		return err
	}
	scan.windows = scan.windows[:keep]
	return scan.rebuild(r)
}

func (scan *daScan) retain(r route, finalized l1Point, verified []verifiedBatch, now time.Time, retention time.Duration) error {
	next := scan.cursor
	next.Tentative = append(slices.Clone(next.Tentative), verified...)
	for len(next.Tentative) != 0 && next.Tentative[0].lastL1() <= finalized.Number {
		b := &next.Tentative[0]
		next.Prefix, next.PrefixAt, next.PrefixEvidence = &b.Head, finalized, &b.daEvidence
		next.Tentative = next.Tentative[1:]
	}
	prune := retention > 0 && !now.Before(scan.pruneAt)
	expired := 0
	if prune {
		expired = scan.expiredWindows(now.Add(-retention), finalized.Number)
		if expired != 0 {
			next.Floor = scan.windows[expired-1].End
		}
	}
	// Reevaluate compact dependencies when the irreversible prefix advances,
	// even when the next expiry cycle has no expired raw windows.
	rebuild := expired != 0 || (next.Prefix != scan.cursor.Prefix && len(next.Dependencies) != 0)
	if rebuild {
		next.Dependencies = scan.retainedDependencies(next)
	}
	if next.Prefix != scan.cursor.Prefix || len(verified) != 0 || expired != 0 {
		if err := scan.save(next, scan.windows[:expired]); err != nil {
			return err
		}
	}
	if prune {
		scan.pruneAt = now.Add(daPrunePeriod)
	}
	if !rebuild {
		return nil
	}
	scan.windows = slices.Clone(scan.windows[expired:])
	return scan.rebuild(r)
}

func (scan *daScan) expiredWindows(cutoff time.Time, finalized uint64) int {
	for i, window := range scan.windows {
		if !window.Seen.Before(cutoff) || window.End.Number > finalized {
			return i
		}
	}
	return len(scan.windows)
}

// Whole raw windows expire on schedule. Keep the first-registration log and
// one old copy per matching publication ID for a batch needed by the next
// gap or by publications still in the rolling window.
func (scan *daScan) retainedDependencies(cursor daCursor) []types.Log {
	var strict, stable uint64
	if head := cursor.head(); head != nil {
		strict = head.H
	}
	if cursor.Prefix != nil {
		stable = cursor.Prefix.H
	}
	var deps []types.Log
	for _, b := range scan.items {
		if b.registration.BlockNumber > cursor.Floor.Number || b.manifest.EndHeight <= stable {
			continue
		}
		recent := slices.ContainsFunc(b.publications, func(log types.Log) bool {
			return log.BlockNumber > cursor.Floor.Number
		})
		if b.manifest.StartHeight > strict+1 && !recent {
			continue
		}
		deps = append(deps, b.registration)
		deps = append(deps, b.oldPublications(cursor.Floor.Number)...)
	}
	slices.SortFunc(deps, func(a, b types.Log) int {
		if n := cmp.Compare(a.BlockNumber, b.BlockNumber); n != 0 {
			return n
		}
		return cmp.Compare(a.Index, b.Index)
	})
	return deps
}

func (b *batch) oldPublications(floor uint64) []types.Log {
	seen := make(map[common.Hash]bool)
	var logs []types.Log
	for _, log := range slices.Backward(b.publications) {
		if log.BlockNumber > floor || seen[log.Topics[2]] {
			continue
		}
		_, slice, err := b.publicationSlice(log)
		if err == nil && len(slice) > 0 {
			seen[log.Topics[2]] = true
			logs = append(logs, log)
		}
	}
	return logs
}

func (batch verifiedBatch) lastL1() uint64 {
	height := batch.Registration.Number
	for _, publication := range batch.Publications {
		height = max(height, publication.Number)
	}
	return height
}

func (scan *daScan) save(cursor daCursor, deleteWindows []daWindow) error {
	batch := scan.db.NewBatch()
	defer batch.Close()
	raw, err := json.Marshal(cursor)
	if err != nil {
		return err
	}
	if err := batch.Put([]byte(daCursorKey), raw); err != nil {
		return err
	}
	for _, window := range deleteWindows {
		if err := batch.Delete(windowKey(window.End.Number)); err != nil {
			return err
		}
	}
	if err := batch.Write(); err != nil {
		return err
	}
	if err := scan.db.SyncKeyValue(); err != nil {
		return err
	}
	scan.cursor = cursor
	return nil
}

func windowKey(height uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(daWindowPrefix), height)
}
