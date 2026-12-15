package p2p

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	multistream "github.com/multiformats/go-multistream"

	"github.com/metisl2/metis/internal/telemetry"
)

const statusBytes = 3 * common.HashLength

// A PeerID may have several connections, including distinct relay circuits.
type connectionIdentities struct {
	sync.Mutex
	verified map[string]bool
	pending  map[string]*statusAttempt
}

type statusAttempt struct {
	done chan struct{}
	err  error
}

func (v *connectionIdentities) valid(c network.Conn) bool {
	v.Lock()
	defer v.Unlock()
	return v.verified[c.ID()] && !c.IsClosed()
}

func (h *Host) identity() []byte {
	return slices.Concat(h.instance[:], h.consensusGenesis[:], h.executionGenesis[:])
}

func (h *Host) verifyIdentity(c network.Conn, raw []byte) error {
	if !bytes.Equal(raw, h.identity()) {
		return errors.New("network identity mismatch")
	}
	v := &h.identities
	v.Lock()
	defer v.Unlock()
	if c.IsClosed() {
		return network.ErrNoConn
	}
	v.verified[c.ID()] = true
	return nil
}

func (h *Host) acceptStatus(_ context.Context, s network.Stream) error {
	raw, err := readScopedFrame(bufio.NewReader(s), requestFrame, status.requestLimit, false, s.Scope())
	if err != nil {
		return err
	}
	// Publish the verified state before the peer can open a business stream.
	if err = h.verifyIdentity(s.Conn(), raw); err != nil {
		return err
	}
	if err = writeFrame(s, responseFrame, h.identity(), status.responseLimit, false); err != nil {
		return err
	}
	return writeFrame(s, terminalFrame, nil, 0, false)
}

// Bind negotiation to the selected connection. Host.NewStream could instead
// select another connection to the same peer between Status and the request.
func (h *Host) negotiate(ctx context.Context, s network.Stream, m method) error {
	stop := context.AfterFunc(ctx, func() { _ = s.Reset() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := s.SetDeadline(deadline); err != nil {
		return err
	}
	id := h.IDFor(m)
	if err := s.SetProtocol(id); err != nil {
		return err
	}
	return multistream.SelectProtoOrFail(id, s)
}

func (h *Host) openStream(ctx context.Context, to peer.ID, m method) (network.Stream, error) {
	ctx = network.WithAllowLimitedConn(ctx, "approved circuit")
	if noDial, _ := network.GetNoDial(ctx); !noDial {
		if err := h.Connect(ctx, peer.AddrInfo{ID: to}); err != nil {
			return nil, err
		}
	}
	s, err := h.Network().NewStream(network.WithNoDial(ctx, "already connected"), to)
	if err != nil {
		return nil, err
	}
	if err = h.ensureStatus(ctx, s.Conn()); err != nil {
		_ = s.Reset()
		return nil, fmt.Errorf("status handshake: %w", err)
	}
	if err = h.negotiate(ctx, s, m); err != nil {
		_ = s.Reset()
		return nil, err
	}
	return s, nil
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
		if v.verified[id] {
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
		if ctx.Err() == nil {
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
	s, err := c.NewStream(ctx)
	if err != nil {
		return err
	}
	s = h.observeStream(s, false)
	defer func() { _ = s.Close() }()
	if err = h.negotiate(ctx, s, status); err != nil {
		return err
	}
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
	return h.verifyIdentity(c, raw)
}
