package p2p

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libprotocol "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	multistream "github.com/multiformats/go-multistream"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
)

// Pin the standard relay client's hop stream to the registered transport.
type reservationHost struct {
	host.Host
	conn network.Conn
	stop func() bool
}

func (h *reservationHost) NewStream(ctx context.Context, id peer.ID, ids ...libprotocol.ID) (network.Stream, error) {
	if id != h.conn.RemotePeer() || len(ids) != 1 {
		return nil, errors.New("invalid reservation target")
	}
	s, err := h.conn.NewStream(ctx)
	if err != nil {
		return nil, err
	}
	h.stop = context.AfterFunc(ctx, func() { _ = s.Reset() })
	if err = s.SetProtocol(ids[0]); err == nil {
		err = multistream.SelectProtoOrFail(ids[0], s)
	}
	if err != nil {
		_ = s.Reset()
		return nil, err
	}
	return s, nil
}

// GatewayLease is a value snapshot. Registration and relay capacity have
// independent hard expiries even when a renewal fails.
type GatewayLease struct {
	conn             network.Conn
	route            protocol.SignedRoute
	renewAt, expires time.Time
}

func (l GatewayLease) Connection() string {
	if l.conn == nil || l.conn.IsClosed() {
		return ""
	}
	return l.conn.ID()
}

func (l GatewayLease) Valid(auth consensus.RouteAuthority, now time.Time) bool {
	r := l.route.Record
	return l.Connection() != "" && now.Before(l.expires) && r.Instance == auth.Instance && auth.AllowsRegisteredRoute(&r, uint64(now.Unix())) // #nosec G115 -- live routing clock
}
func (l GatewayLease) Renewal() time.Time { return l.renewAt }

type Reservations map[peer.ID]GatewayLease

func (held Reservations) Ensure(ctx context.Context, h *Host, g peer.AddrInfo, route protocol.SignedRoute) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	l := held[g.ID]
	if l.Connection() == "" {
		delete(held, g.ID)
		if err := h.Connect(ctx, g); err != nil {
			return err
		}
		_, path, err := h.RemoteProgress(ctx, g.ID)
		if err != nil {
			return err
		}
		l = GatewayLease{}
		for _, c := range h.Network().ConnsToPeer(g.ID) {
			if c.ID() == path {
				l.conn = c
				break
			}
		}
		if l.conn == nil {
			return network.ErrNoConn
		}
	}
	if !bytes.Equal(l.route.Signature, route.Signature) || l.route.Record.Expires <= routeTime() {
		raw, err := protocol.MarshalSSZ(&route)
		if err != nil {
			return err
		}
		if _, err = h.exchange(ctx, streamTarget{peer: g.ID, circuit: l.conn}, register, raw, nil); err != nil {
			return err
		}
		l.route = route
		held[g.ID] = l
	}
	if time.Now().Before(l.renewAt) {
		return nil
	}
	action := "create"
	if !l.expires.IsZero() {
		action = "renew"
	}
	pinned := &reservationHost{Host: h.Host, conn: l.conn}
	result, err := client.Reserve(ctx, pinned, g)
	if pinned.stop != nil {
		pinned.stop()
	}
	if t := h.metrics.Load(); t != nil {
		t.Reservations.WithLabelValues(action, telemetry.Result(err)).Inc()
	}
	if err != nil {
		return err
	}
	l.expires = result.Expiration
	l.renewAt = l.expires.Add(-min(30*time.Second, time.Until(l.expires)/2))
	held[g.ID] = l
	return nil
}
