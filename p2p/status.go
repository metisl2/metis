package p2p

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	multistream "github.com/multiformats/go-multistream"

	"github.com/metisl2/metis/internal/telemetry"
)

const statusBytes = 3 * common.HashLength

type statusDirection uint8

const (
	inboundVerified statusDirection = 1 << iota
	outboundVerified
)

// A PeerID may have several connections, including distinct relay circuits.
type connectionIdentities struct {
	sync.Mutex
	verified map[string]statusDirection
	pending  map[string]*statusAttempt
}

type statusAttempt struct {
	done chan struct{}
	err  error
}

func (v *connectionIdentities) valid(c network.Conn, direction statusDirection) bool {
	v.Lock()
	defer v.Unlock()
	return v.verified[c.ID()]&direction != 0 && !c.IsClosed()
}

func (h *Host) identity() []byte {
	return slices.Concat(h.instance[:], h.consensusGenesis[:], h.executionGenesis[:])
}

func (h *Host) verifyIdentity(c network.Conn, raw []byte, direction statusDirection) error {
	if !bytes.Equal(raw, h.identity()) {
		return errors.New("network identity mismatch")
	}
	v := &h.identities
	v.Lock()
	defer v.Unlock()
	if c.IsClosed() {
		return network.ErrNoConn
	}
	v.verified[c.ID()] |= direction
	return nil
}

func (h *Host) acceptStatus(_ context.Context, s network.Stream) error {
	raw, err := readScopedFrame(bufio.NewReader(s), requestFrame, status.requestLimit, false, s.Scope())
	if err != nil {
		return err
	}
	// Publish the verified state before the peer can open a business stream.
	if err = h.verifyIdentity(s.Conn(), raw, inboundVerified); err != nil {
		return err
	}
	if err = writeFrame(s, responseFrame, h.identity(), status.responseLimit, false); err != nil {
		return err
	}
	return writeFrame(s, terminalFrame, nil, 0, false)
}

// Keep connection, scope and reset operations on the selected stream.
type negotiatedStream struct {
	network.Stream
	rw multistream.LazyConn
}

func (s negotiatedStream) Read(b []byte) (int, error)  { return s.rw.Read(b) }
func (s negotiatedStream) Write(b []byte) (int, error) { return s.rw.Write(b) }

// Host.NewStream could select a different connection after Status.
func (h *Host) negotiate(ctx context.Context, s network.Stream, m method) (network.Stream, error) {
	deadline, _ := ctx.Deadline()
	if err := s.SetDeadline(deadline); err != nil {
		return nil, err
	}
	id := h.IDFor(m)
	if err := s.SetProtocol(id); err != nil {
		return nil, err
	}
	// Selection evidence must start only after successful negotiation.
	if m != deliveryStream {
		if supported, err := h.Peerstore().FirstSupportedProtocol(s.Conn().RemotePeer(), id); err == nil && supported == id {
			return negotiatedStream{s, multistream.NewMSSelect(s, id)}, nil
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = s.Reset() })
	defer stop()
	if err := multistream.SelectProtoOrFail(id, s); err != nil {
		return nil, err
	}
	if m != deliveryStream {
		_ = h.Peerstore().AddProtocols(s.Conn().RemotePeer(), id)
	}
	return s, nil
}

// Public services select by peer. A selected Circuit must never be
// replaced by the swarm's preferred connection to the same peer.
type streamTarget struct {
	peer    peer.ID
	circuit network.Conn
}

func (h *Host) openStream(ctx context.Context, to streamTarget, m method) (network.Stream, error) {
	ctx = network.WithAllowLimitedConn(ctx, "approved circuit")
	var s network.Stream
	var err error
	if to.circuit != nil {
		s, err = to.circuit.NewStream(ctx)
	} else {
		if noDial, _ := network.GetNoDial(ctx); !noDial {
			if err := h.Connect(ctx, peer.AddrInfo{ID: to.peer}); err != nil {
				return nil, err
			}
		}
		s, err = h.Network().NewStream(network.WithNoDial(ctx, "already connected"), to.peer)
	}
	if err != nil {
		return nil, err
	}
	if err = h.ensureStatus(ctx, s.Conn()); err != nil {
		_ = s.Reset()
		return nil, fmt.Errorf("status handshake: %w", err)
	}
	stream, err := h.negotiate(ctx, s, m)
	if err != nil {
		_ = s.Reset()
		return nil, err
	}
	return stream, nil
}

func (h *Host) ensureStatus(ctx context.Context, c network.Conn) error {
	v := &h.identities
	id := c.ID()
	for {
		v.Lock()
		if c.IsClosed() {
			v.Unlock()
			return network.ErrNoConn
		}
		if v.verified[id]&outboundVerified != 0 {
			v.Unlock()
			return nil
		}
		if attempt := v.pending[id]; attempt != nil {
			v.Unlock()
			select {
			case <-attempt.done:
				if attempt.err != nil {
					return attempt.err
				}
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		attempt := &statusAttempt{done: make(chan struct{})}
		v.pending[id] = attempt
		v.Unlock()

		err := h.exchangeStatus(ctx, c)
		v.Lock()
		// A caller with a shorter deadline must not cancel other callers' work.
		// The transport timer can fire before the context timer.
		deadline, bounded := ctx.Deadline()
		timeout, ok := errors.AsType[net.Error](err)
		callerTimeout := bounded && ok && timeout.Timeout() && !time.Now().Before(deadline)
		if ctx.Err() == nil && !callerTimeout {
			attempt.err = err
		}
		delete(v.pending, id)
		close(attempt.done)
		v.Unlock()
		return err
	}
}

func (h *Host) exchangeStatus(ctx context.Context, c network.Conn) (retErr error) {
	ctx, finish := h.request(ctx, status, "outbound")
	defer func() { finish(telemetry.Result(retErr)) }()
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	rawStream, err := c.NewStream(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = rawStream.Close() }()
	s, err := h.negotiate(ctx, rawStream, status)
	if err != nil {
		return err
	}
	s = h.observeStream(s, false)
	stop := context.AfterFunc(ctx, func() { _ = s.Reset() })
	defer stop()
	if err = writeFrame(s, requestFrame, h.identity(), status.requestLimit, false); err != nil {
		return err
	}
	r := bufio.NewReader(s)
	raw, err := readScopedFrame(r, responseFrame, status.responseLimit, false, s.Scope())
	if err != nil {
		return err
	}
	if _, err = readFrame(r, terminalFrame, 0, false); err != nil {
		return err
	}
	return h.verifyIdentity(c, raw, outboundVerified)
}
