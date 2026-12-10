package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/spf13/cobra"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/protocol"
)

type commitSource struct {
	url      string
	domain   protocol.BlockIDDomain
	profiles da.ProfilesAt
}

func (s commitSource) read(ctx context.Context, height uint64) (protocol.Head, []byte, error) {
	return s.readCommit(ctx, height, false)
}

func (s commitSource) readCommit(ctx context.Context, height uint64, headerOnly bool) (protocol.Head, []byte, error) {
	u := fmt.Sprintf("%s/committed/%d", strings.TrimRight(s.url, "/"), height)
	if headerOnly {
		u += "?form=header"
	}
	b, err := get(ctx, u, 2*protocol.MaxRecordBytes)
	if err != nil {
		return protocol.Head{}, nil, err
	}
	var entry struct {
		Head            protocol.Head
		Record          []byte
		ExecutionHeader *types.Header
		ResultHeader    *protocol.ResultHeader
	}
	if err = json.Unmarshal(b, &entry); err != nil {
		return protocol.Head{}, nil, err
	}
	if entry.Head.H != height {
		return protocol.Head{}, nil, errors.New("wrong source height")
	}
	if height != 0 {
		h := entry.ResultHeader
		if !headerOnly || h == nil {
			r, err := protocol.DecodeRecord(entry.Record)
			if err != nil {
				return protocol.Head{}, nil, err
			}
			h = &r.Header
		}
		root, err := protocol.HashTreeRoot(h)
		if err != nil {
			return protocol.Head{}, nil, err
		}
		el := entry.ExecutionHeader
		if el == nil {
			return protocol.Head{}, nil, fmt.Errorf("%w: committed execution header", errNotAvailable)
		}
		if el.Number == nil || !el.Number.IsUint64() || el.Hash() != h.ExecutionHash {
			return protocol.Head{}, nil, errors.New("invalid committed execution header")
		}
		expected := protocol.Head{H: h.Height, E: el.Number.Uint64(), Time: h.Time, BlockID: common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root), s.domain)), ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: el.Root}
		if entry.Head != expected {
			return protocol.Head{}, nil, errors.New("record differs from installed source commit")
		}
	}
	return entry.Head, entry.Record, nil
}

func (s commitSource) installed(ctx context.Context) func(uint64) (protocol.Head, error) {
	return func(h uint64) (protocol.Head, error) {
		head, _, err := s.readCommit(ctx, h, true)
		return head, err
	}
}

func (s commitSource) verifyGenesis(ctx context.Context, img *genesis.Image) error {
	anchor, _, err := s.read(ctx, 0)
	if err != nil {
		return err
	}
	g := img.Commitments
	if anchor.E != img.Execution.Number || anchor.BlockID != g.GenesisBlockID || anchor.ConsensusRoot != g.ConsensusStateRoot || anchor.ExecutionRoot != g.ExecutionStateRoot || anchor.ExecutionHash != g.ExecutionBlockHash || anchor.Time != img.Execution.Timestamp {
		return errors.New("source genesis mismatch")
	}
	return nil
}

func (s commitSource) next(ctx context.Context, height uint64) ([]byte, error) {
	_, raw, err := s.wait(ctx, height)
	return raw, err
}
func (s commitSource) wait(ctx context.Context, height uint64) (protocol.Head, []byte, error) {
	for {
		head, raw, err := s.read(ctx, height)
		if !temporarilyUnavailable(err) {
			return head, raw, err
		}
		select {
		case <-ctx.Done():
			return protocol.Head{}, nil, context.Cause(ctx)
		case <-time.After(time.Second):
		}
	}
}

func followCommand(db, source *string) *cobra.Command {
	cmd := &cobra.Command{Use: "follow", Args: cobra.NoArgs, Short: "Collect from a running local node and serve Prepared batches concurrently"}
	node := cmd.Flags().String("node", "", "source node administrative URL")
	route := cmd.Flags().String("route", "", "approved Ethereum deployment and reference CL/EL endpoints")
	addr := cmd.Flags().String("listen", "127.0.0.1:8080", "Prepared API listener")
	duration := cmd.Flags().Duration("duration", time.Minute, "maximum collecting time")
	token := cmd.Flags().String("prover-token-file", "", "bearer token file for private prover input reads")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return follow(cmd.Context(), *db, *source, *node, *route, *addr, *token, *duration, cmd.OutOrStdout())
	}
	return cmd
}

func follow(parent context.Context, dir, source, node, route, addr, proverTokenFile string, duration time.Duration, output io.Writer) (result error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	if dir == "" || node == "" {
		return errors.New("archive and node required")
	}
	img, err := genesis.BuildApproved(source, "contracts/out")
	if err != nil {
		return err
	}
	src := commitSource{url: node, domain: protocol.BlockIDDomain(img.ConsensusProfile().BlockDomain), profiles: img.ProfilesAt}
	a, err := da.OpenArchive(dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	configured, err := jsonfile.Read[struct{ Network, Instance common.Hash }](route)
	if err != nil {
		return err
	}
	if configured.Network != img.ConsensusProfile().Instance || configured.Instance == (common.Hash{}) {
		return errors.New("unexpected settlement deployment")
	}
	if _, err = a.BoundTo(configured.Network); err != nil {
		return err
	}
	routeHead := func(ctx context.Context) (da.SettlementTarget, protocol.Head, error) {
		return settlementRoute(ctx, route, img, a, src.installed(ctx))
	}
	done := make(chan error, 1)
	go func() {
		err := serve(ctx, a, addr, proverTokenFile, output)
		cancel(err)
		done <- err
	}()
	defer func() {
		cancel(nil)
		serveErr := <-done
		if parent.Err() == context.Canceled {
			if errors.Is(result, context.Canceled) {
				result = nil
			}
			if errors.Is(serveErr, context.Canceled) {
				serveErr = nil
			}
		}
		if serveErr != nil && !errors.Is(result, serveErr) {
			result = errors.Join(result, serveErr)
		}
	}()
	return src.followCollections(ctx, a, img, duration, routeHead)
}

func (s commitSource) followCollections(ctx context.Context, a *da.Archive, img *genesis.Image, duration time.Duration, routeHead func(context.Context) (da.SettlementTarget, protocol.Head, error)) error {
	if err := s.awaitUpstream(ctx, a, func(check context.Context) error { return s.verifyGenesis(check, img) }); err != nil {
		return err
	}
	for ctx.Err() == nil {
		var target da.SettlementTarget
		var accepted, head protocol.Head
		if err := s.awaitUpstream(ctx, a, func(check context.Context) error {
			var err error
			target, accepted, err = routeHead(check)
			if err == nil {
				head, err = a.CoveredHead(accepted, target, s.domain, s.installed(check))
			}
			return err
		}); err != nil {
			return err
		}
		if err := collectWhileCurrent(ctx, a, s, duration, head, target, accepted, routeHead); err != nil {
			return err
		}
	}
	return context.Cause(ctx)
}

func (s commitSource) awaitUpstream(ctx context.Context, a *da.Archive, probe func(context.Context) error) error {
	for ctx.Err() == nil {
		deadline, err := a.SealExpiredCollection(ctx, s.domain, s.profiles)
		if err != nil {
			return err
		}
		ready, err := probeCollection(ctx, deadline, probe)
		if err != nil || ready {
			return err
		}
	}
	return context.Cause(ctx)
}

// Bound upstream reads and the retry wait by the persisted local sealing deadline.
func probeCollection(ctx context.Context, deadline time.Time, probe func(context.Context) error) (bool, error) {
	check := ctx
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		check, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	err := probe(check)
	if temporarilyUnavailable(err) {
		select {
		case <-check.Done():
		case <-time.After(time.Second):
		}
		return false, context.Cause(ctx)
	}
	if errors.Is(check.Err(), context.DeadlineExceeded) && (err == nil || errors.Is(err, context.DeadlineExceeded)) {
		return false, context.Cause(ctx)
	}
	return err == nil, err
}

func collectWhileCurrent(ctx context.Context, a *da.Archive, src commitSource, duration time.Duration, head protocol.Head, target da.SettlementTarget, accepted protocol.Head, routeHead func(context.Context) (da.SettlementTarget, protocol.Head, error)) error {
	// A changed parent invalidates the collecting path even while the
	// source is idle. Stable views leave its original timer running.
	collecting, stop := context.WithCancelCause(ctx)
	changed := errors.New("settlement parent changed")
	watched := make(chan struct{})
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	go watchParent(collecting, stop, watched, changed, target, accepted, routeHead, poll.C)
	probe := func(ctx context.Context, height uint64) ([]byte, error) {
		_, raw, err := src.read(ctx, height)
		if temporarilyUnavailable(err) {
			return nil, nil
		}
		return raw, err
	}
	policy := da.CollectionPolicy{Through: math.MaxUint64, MaxWait: duration, Compress: true, ReadInstalled: probe}
	_, err := a.Collect(collecting, head, target, src.domain, policy, src.next, src.profiles)
	stop(nil)
	<-watched
	cause := context.Cause(collecting)
	if errors.Is(cause, changed) {
		return nil
	}
	if cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

func watchParent(collecting context.Context, stop context.CancelCauseFunc, watched chan struct{}, changed error, target da.SettlementTarget, accepted protocol.Head, routeHead func(context.Context) (da.SettlementTarget, protocol.Head, error), ticks <-chan time.Time) {
	defer close(watched)
	for {
		select {
		case <-collecting.Done():
			return
		case <-ticks:
			newTarget, next, e := routeHead(collecting)
			if temporarilyUnavailable(e) {
				continue
			}
			if e != nil {
				stop(e)
				return
			}
			if newTarget != target || next != accepted {
				stop(changed)
				return
			}
		}
	}
}
