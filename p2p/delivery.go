package p2p

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
)

// During an idle delivery the winner can send its candidate on the open stream.
// Each idle interval ends in a fresh round trip over that same Circuit.
const (
	idleInterval           = 100 * time.Millisecond
	readyFrame        byte = 4
	challengeFrame    byte = 5
	echoFrame         byte = 6
	windowClosedFrame byte = 7
	challengeBytes         = 16
)

var deliveryStream = method{"auction/selection", methodV1, controlLimit, protocol.MaxCandidateDeliveryBytes, false, true}

// The handler authenticates the entire selection before acknowledging readiness.
// A candidate can become available at any point on the live authorization.
func (h *Host) HandleDelivery(ctx context.Context, authorize func(context.Context, peer.ID, []byte) (<-chan []byte, error)) {
	h.handleStream(ctx, deliveryStream, nil, func(ctx context.Context, s network.Stream) error {
		r := bufio.NewReader(s)
		raw, err := readScopedFrame(r, requestFrame, deliveryStream.requestLimit, false, s.Scope())
		if err != nil {
			return err
		}
		candidates, err := authorize(ctx, s.Conn().RemotePeer(), raw)
		if err != nil {
			return err
		}
		if err = writeFrame(s, readyFrame, nil, 0, false); err != nil {
			return err
		}
		return serveReveals(ctx, s, r, candidates)
	})
}
func serveReveals(ctx context.Context, s network.Stream, r *bufio.Reader, candidates <-chan []byte) error {
	tick := time.NewTicker(idleInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case candidate, ok := <-candidates:
			if !ok {
				return io.EOF
			}
			return sendReveal(s, r, responseFrame, candidate)
		case <-tick.C:
			done, err := answerProbe(s, r, candidates)
			if err != nil || done {
				return err
			}
		}
	}
}

func sendReveal(s io.Writer, r *bufio.Reader, kind byte, candidate []byte) error {
	if len(candidate) == 0 {
		return errors.New("empty Reveal")
	}
	if err := writeFrame(s, kind, candidate, protocol.MaxCandidateDeliveryBytes, true); err != nil {
		return err
	}
	if _, err := readFrame(r, terminalFrame, 0, false); err != nil {
		return err
	}
	if obs, ok := s.(observedStream); ok {
		obs.metrics.Delivery.WithLabelValues("ack_received").Inc()
	}
	return writeFrame(s, terminalFrame, nil, 0, false)
}

func answerProbe(s io.Writer, r *bufio.Reader, candidates <-chan []byte) (bool, error) {
	if err := writeFrame(s, responseFrame, nil, protocol.MaxCandidateDeliveryBytes, false); err != nil {
		return false, err
	}
	challenge, err := readScopedFrame(r, challengeFrame, challengeBytes, false, writerScope(s))
	if err != nil {
		return false, err
	}
	if len(challenge) != challengeBytes {
		return false, errors.New("invalid circuit challenge")
	}
	if err = writeFrame(s, echoFrame, challenge, challengeBytes, false); err != nil {
		return false, err
	}
	cmd, err := readScopedFrame(r, terminalFrame, 1, false, writerScope(s))
	if err != nil {
		return false, err
	}
	if len(cmd) == 0 {
		// A candidate may have become ready while the probe owned the stream.
		// Finish that handoff before acknowledging an empty window.
		select {
		case candidate := <-candidates:
			return true, sendReveal(s, r, windowClosedFrame, candidate)
		default:
			return true, writeFrame(s, windowClosedFrame, nil, 0, false)
		}
	}
	if cmd[0] != 1 {
		return false, errors.New("invalid continuation")
	}
	return false, nil
}

func (h *Host) Deliver(ctx, setup context.Context, conn network.Conn, via peer.ID, req []byte, round common.Hash, deadlineSecond uint64, receive func(func() ([]byte, error)) error) (window *protocol.CircuitWindow, retErr error) {
	ctx, finish := h.request(ctx, deliveryStream, "outbound")
	defer func() { finish(telemetry.Result(retErr)) }()
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	stream, err := h.openStream(setup, streamTarget{circuit: conn}, deliveryStream)
	if err != nil {
		return nil, err
	}
	stream = h.observeStream(stream, true)
	defer func() { _ = stream.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	defer stop()
	deadline, _ := setup.Deadline()
	if err = stream.SetDeadline(deadline); err != nil {
		return nil, err
	}
	addr := stream.Conn().RemoteMultiaddr()
	if !h.gate.circuit(addr) {
		return nil, errors.New("delivery requires an approved circuit")
	}
	prefix, _ := ma.SplitLast(addr)
	_, relay := ma.SplitLast(prefix)
	if relay.Value() != via.String() {
		return nil, errors.New("selection used a different relay")
	}
	sent := time.Now()
	evidence := protocol.CircuitWindow{Gateway: []byte(via), Winner: []byte(conn.RemotePeer()), SentNanos: uint64(sent.UnixNano())}
	if err = writeFrame(stream, requestFrame, req, deliveryStream.requestLimit, false); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(stream)
	if _, err = readFrame(reader, readyFrame, 0, false); err != nil {
		return &evidence, err
	}
	ready := time.Now()
	// Once READY is obtained, keep the continuous service window through
	// its closing handshake even when setup shared a budget with a standby.
	deadline, _ = ctx.Deadline()
	// READY establishes the service window only if setup has not frozen.
	// If already draining, the original setup reference remains the cap.
	if release, bindErr := h.bindAuction(ctx, conn, deliveryStream, round, deadline); bindErr == nil {
		defer release()
	}
	if err = stream.SetDeadline(deadline); err != nil {
		return &evidence, err
	}

	evidence.ReadyNanos = uint64(ready.UnixNano())
	observeInterval(&evidence, sent, ready)
	err = receiveReveals(stream, reader, receive, ready, deadlineSecond, &evidence)
	return &evidence, err
}
func receiveReveals(stream network.Stream, reader *bufio.Reader, receive func(func() ([]byte, error)) error, ready time.Time, deadlineSecond uint64, evidence *protocol.CircuitWindow) error {
	previous := ready
	for {
		read, err := readObject(reader, responseFrame, protocol.MaxCandidateDeliveryBytes, true, stream.Scope(), nil)
		if err != nil {
			return err
		}
		// Distinguish an idle frame without decompressing a candidate before its
		// receipt timestamp. A zero-length canonical response is the idle signal.
		if !read.empty {
			return receiveReveal(stream, reader, read, receive)
		}
		before := time.Now()
		if err = probeCircuit(stream, reader); err != nil {
			return err
		}
		now := time.Now()
		observeInterval(evidence, previous, now)
		if before.Round(0).Before(previous.Round(0)) || now.Round(0).Before(before.Round(0)) {
			evidence.ClockRollback = true
		}
		evidence.Probes++
		previous = now
		if uint64(before.Unix()) > deadlineSecond { // #nosec G115 -- local Unix seconds
			return closeWindow(stream, reader, ready, previous, evidence, receive)
		}
		if err = writeFrame(stream, terminalFrame, []byte{1}, 1, false); err != nil {
			return err
		}
	}
}

func receiveReveal(stream io.Writer, reader *bufio.Reader, read *encodedObject, receive func(func() ([]byte, error)) error) error {
	if err := receive(read.decode); err != nil {
		return err
	}
	if err := writeFrame(stream, terminalFrame, nil, 0, false); err != nil {
		return err
	}
	if obs, ok := stream.(observedStream); ok {
		obs.metrics.Delivery.WithLabelValues("ack_sent").Inc()
	}
	_, err := readFrame(reader, terminalFrame, 0, false)
	return err
}

func closeWindow(stream network.Stream, reader *bufio.Reader, ready, previous time.Time, evidence *protocol.CircuitWindow, receive func(func() ([]byte, error)) error) error {
	if err := writeFrame(stream, terminalFrame, nil, 1, false); err != nil {
		return err
	}
	closed, err := readObject(reader, windowClosedFrame, protocol.MaxCandidateDeliveryBytes, true, stream.Scope(), nil)
	if err != nil {
		return err
	}
	if !closed.empty {
		return receiveReveal(stream, reader, closed, receive)
	}
	now := time.Now()
	observeInterval(evidence, previous, now)
	evidence.ClosedNanos = uint64(now.UnixNano())
	evidence.ElapsedNanos = uint64(max(now.Sub(ready), 0))
	return nil
}

// Keep both clocks: the wall clock defines the signed cutoff while the
// monotonic clock measures how long the stream was actually available.
func observeInterval(w *protocol.CircuitWindow, previous, current time.Time) {
	wall := current.Round(0).Sub(previous.Round(0))
	elapsed := current.Sub(previous)
	if wall < 0 || elapsed < 0 {
		w.ClockRollback = true
	}
	w.MaxGapNanos = max(w.MaxGapNanos, uint64(max(wall, elapsed, 0)))
}

func probeCircuit(stream network.Stream, reader *bufio.Reader) error {
	var challenge [challengeBytes]byte
	if _, err := rand.Read(challenge[:]); err != nil {
		return err
	}
	if err := writeFrame(stream, challengeFrame, challenge[:], challengeBytes, false); err != nil {
		return err
	}
	echo, err := readScopedFrame(reader, echoFrame, challengeBytes, false, writerScope(stream))
	if err != nil || !bytes.Equal(echo, challenge[:]) {
		return errors.New("delivery circuit challenge failed")
	}
	return nil
}

func writerScope(w io.Writer) network.StreamScope {
	if s, ok := w.(network.Stream); ok {
		return s.Scope()
	}
	return nil
}
