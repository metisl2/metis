package p2p

import (
	"context"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
)

type auctionUse struct {
	round  common.Hash
	method method
	until  time.Time
}

// bindAuction serializes path use with replacement. Only authenticated
// work should be bound. A cached route never retains a connection.
func (h *Host) bindAuction(ctx context.Context, c network.Conn, m method, round common.Hash, until time.Time) (func(), error) {
	if d, ok := ctx.Deadline(); ok && d.Before(until) {
		until = d
	}
	if !time.Now().Before(until) {
		return nil, context.DeadlineExceeded
	}
	h.lock.Lock()
	st := h.connections[c.ID()]
	if st != nil && st.drained != nil && (m == l1Witness || m == BidUpdate) && st.supports(round, m) {
		// The parent already provides the only allowed lifetime.
		h.lock.Unlock()
		return func() {}, nil
	}
	if h.closing || st == nil || !st.admitted || st.replacing || st.drained != nil || c.IsClosed() {
		h.lock.Unlock()
		return nil, network.ErrNoConn
	}
	if st.uses == nil {
		st.uses = make(map[*auctionUse]struct{})
	}
	use := &auctionUse{round, m, until}
	st.uses[use] = struct{}{}
	h.lock.Unlock()
	bound, cancel := context.WithDeadline(ctx, until)
	release := sync.OnceFunc(func() {
		h.lock.Lock()
		delete(st.uses, use)
		if st.drained != nil && len(st.uses) == 0 {
			signal(st.drained)
		}
		h.lock.Unlock()
		cancel()
	})
	stop := context.AfterFunc(st.ctx, cancel)
	context.AfterFunc(bound, func() { stop(); release() })
	return release, nil
}

// AcceptOpen binds the authenticated request through the initial reply
// and any synchronous post-ACK update work on this exact connection.
func (h *Host) AcceptOpen(ctx context.Context, round common.Hash, until time.Time) error {
	return h.acceptOperation(ctx, Open, round, until)
}
func (h *Host) acceptOperation(ctx context.Context, m method, round common.Hash, until time.Time) error {
	duty, _ := ctx.Value(openDutyKey{}).(*openDuty)
	if duty == nil || duty.release != nil {
		return nil
	}
	var err error
	duty.release, err = h.bindAuction(duty.ctx, duty.conn, m, round, minTime(duty.until, until))
	return err
}

func minTime(a, b time.Time) time.Time {
	if b.IsZero() || a.Before(b) {
		return a
	}
	return b
}

type openDutyKey struct{}
type openDuty struct {
	method  method
	until   time.Time
	ctx     context.Context
	conn    network.Conn
	release func()
}

type updateWindow struct {
	round common.Hash
	ctx   context.Context
}

func (h *Host) holdUpdates(conn network.Conn, round common.Hash) func() {
	h.lock.RLock()
	w := h.updates
	h.lock.RUnlock()
	if w != nil && w.round == round {
		deadline, _ := w.ctx.Deadline()
		release, _ := h.bindAuction(w.ctx, conn, BidUpdate, round, deadline)
		return release
	}
	return nil
}

func inboundDuty(ctx context.Context, c network.Conn, m method, until time.Time) (context.Context, func()) {
	switch m {
	case Open, deliveryStream, Recover, l1Witness, BidUpdate:
		duty := &openDuty{method: m, ctx: ctx, conn: c, until: until}
		return context.WithValue(ctx, openDutyKey{}, duty), func() {
			if duty.release != nil {
				duty.release()
			}
		}
	default:
		return ctx, func() {}
	}
}

func (h *Host) waitCircuit(ctx context.Context, c network.Conn) error {
	if err := h.waitReady(ctx, c); err != nil {
		return err
	}
	if !h.acceptingStream(c, Open) {
		return network.ErrNoConn
	}
	return nil
}

// Reverse work can consume an existing frozen duty, never extend it.
func (h *Host) allowedReverse(ctx context.Context, round common.Hash) bool {
	duty, _ := ctx.Value(openDutyKey{}).(*openDuty)
	if duty == nil {
		return false
	}
	h.lock.RLock()
	defer h.lock.RUnlock()
	st := h.connections[duty.conn.ID()]
	if st == nil {
		return false
	}
	if st.drained == nil {
		return true
	}
	return st.supports(round, duty.method)
}
func (st *connectionState) supports(round common.Hash, m method) bool {
	for use := range st.uses {
		if use.round == round && (use.method == Open || m == BidUpdate && use.method == BidUpdate) && time.Now().Before(use.until) {
			return true
		}
	}
	return false
}
