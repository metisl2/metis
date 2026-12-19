package indexer

import (
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
)

type commonSource struct {
	primary, archive *gethrpc.Client
	tip              protocol.Head
	matched          *hexutil.Uint64
}

func readHead(ctx context.Context, client *gethrpc.Client, height *hexutil.Uint64) (protocol.Head, error) {
	var head *protocol.Head
	if err := client.CallContext(ctx, &head, "metis_getCommonHead", height); err != nil {
		return protocol.Head{}, err
	}
	if head == nil {
		return protocol.Head{}, errors.New("common head unavailable")
	}
	return *head, nil
}

func (s *commonSource) matchArchive(ctx context.Context) error {
	tip, err := readHead(ctx, s.archive, nil)
	if err != nil {
		return err
	}
	at := hexutil.Uint64(min(tip.H, s.tip.H))
	a, err := readHead(ctx, s.archive, &at)
	if err != nil {
		return err
	}
	b, err := readHead(ctx, s.primary, &at)
	if err != nil {
		return err
	}
	if a != b {
		return errors.New("archive and primary common heads conflict")
	}
	s.matched = &at
	return nil
}

func (s *commonSource) headAt(ctx context.Context, h hexutil.Uint64) (protocol.Head, error) {
	head, err := readHead(ctx, s.primary, &h)
	if err == nil || s.archive == nil {
		return head, err
	}
	if s.matched == nil {
		if err := s.matchArchive(ctx); err != nil {
			return protocol.Head{}, err
		}
	}
	if h > *s.matched {
		return protocol.Head{}, err
	}
	return readHead(ctx, s.archive, &h)
}

func readOutboxBlock(ctx context.Context, client *gethrpc.Client, n hexutil.Uint64) (*metisrpc.OutboxBlock, error) {
	var b *metisrpc.OutboxBlock
	if err := client.CallContext(ctx, &b, "metis_getOutboxBlock", n); err != nil {
		return nil, err
	}
	if b == nil {
		return nil, errors.New("outbox block unavailable")
	}
	return b, nil
}

var errIncompleteBlock = errors.New("incomplete or inconsistent authenticated block material")

// install retries missing or inconsistent transport data against the same pinned
// head. A local commit error or an authenticated protocol error stops the index.
func (s *commonSource) install(ctx context.Context, n hexutil.Uint64, apply func(*metisrpc.OutboxBlock) error) error {
	expected, err := s.headAt(ctx, n)
	if err != nil {
		return err
	}
	if uint64(n) == s.tip.H && expected != s.tip {
		return errors.New("source changed the fixed common head")
	}
	var faults []error
	for _, source := range []*gethrpc.Client{s.primary, s.archive} {
		if source == nil {
			continue
		}
		b, err := readOutboxBlock(ctx, source, n)
		if err == nil && b.Head != expected {
			err = errors.New("outbox block differs from fixed common head")
		}
		if err == nil {
			err = apply(b)
			if !errors.Is(err, errIncompleteBlock) {
				return err
			}
		}
		faults = append(faults, err)
	}
	return fmt.Errorf("height %d: %w", n, errors.Join(faults...))
}

func (x *Index) metisStart(ctx context.Context, image *genesis.Image, heads *commonSource) (position, error) {
	zero := hexutil.Uint64(0)
	base, err := heads.headAt(ctx, zero)
	if err != nil {
		return position{}, err
	}
	c := image.Commitments
	if base.H != 0 || base.E != image.Execution.Number || base.ExecutionHash != c.ExecutionBlockHash || base.ExecutionRoot != c.ExecutionStateRoot || base.BlockID != c.GenesisBlockID || base.ConsensusRoot != c.ConsensusStateRoot {
		return position{}, errors.New("source differs from approved Genesis")
	}
	if _, _, ok := image.OutboxProfile(); !ok {
		return position{}, errors.New("missing Genesis bridge configuration")
	}
	p, err := x.cursor()
	if errors.Is(err, pebble.ErrNotFound) {
		p.Head = base
		err = x.save(p)
	}
	if err != nil {
		return position{}, err
	}
	if err = x.checkMetisCursor(p); err != nil {
		return position{}, err
	}
	s, err := x.At(0)
	if err != nil || s.Head != base {
		return position{}, errors.New("index Genesis mismatch")
	}
	overlap := min(p.Head.H, heads.tip.H)
	common, err := x.At(overlap)
	if err != nil {
		return p, err
	}
	cursor := hexutil.Uint64(overlap)
	current, err := heads.headAt(ctx, cursor)
	if err != nil {
		return p, err
	}
	if current != common.Head {
		return p, errors.New("indexed common head conflicts with source")
	}
	return p, nil
}

type metisOutbox struct {
	domain             bridge.SourceDomain
	id                 common.Hash
	capacity           uint64
	outbox, dispatcher common.Address
}

func metisSource(image *genesis.Image) metisOutbox {
	frozen := image.FrozenExecution()
	_, dispatcher := image.RefundDispatchers()
	domain, capacity, _ := image.OutboxProfile()
	return metisOutbox{domain: domain, id: frozen.OutboxDomain, capacity: capacity, outbox: frozen.Outbox, dispatcher: dispatcher}
}

// Sync consumes a fixed tip from a verified node and authenticates pruned material at the same head.
func (x *Index) Sync(ctx context.Context, image *genesis.Image, source, archive *gethrpc.Client) (Snapshot, error) {
	x.metisMu.Lock()
	defer x.metisMu.Unlock()
	tip, err := readHead(ctx, source, nil)
	if err != nil {
		return Snapshot{}, err
	}
	heads := commonSource{primary: source, archive: archive, tip: tip}
	p, err := x.metisStart(ctx, image, &heads)
	if err != nil {
		return p.Snapshot, err
	}
	outbox := metisSource(image)
	for p.Head.H < tip.H {
		n := hexutil.Uint64(p.Head.H + 1)
		err = heads.install(ctx, n, func(b *metisrpc.OutboxBlock) error {
			return x.apply(p, b, outbox, nil)
		})
		if err != nil {
			return p.Snapshot, err
		}
		p, err = x.cursor()
		if err != nil {
			return Snapshot{}, err
		}
	}
	return p.Snapshot, nil
}

func (x *Index) checkMetisCursor(p position) error {
	if err := checkRecoveredFrontier(p.Root, &p.Frontier); err != nil {
		return err
	}
	indexed, err := x.At(p.Head.H)
	if err != nil || indexed != p.Snapshot {
		return errors.New("durable cursor differs from indexed height")
	}
	return nil
}
