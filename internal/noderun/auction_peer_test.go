package noderun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
	dynssz "github.com/pk910/dynamic-ssz"

	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/p2p"
	"github.com/metisl2/metis/protocol"
)

var auctionPeerDir = flag.String("auction-peer-dir", "", "directory of the process-test sequencer")

// A real, separately keyed sequencer for the process fault-injection test.
// Only its choice of bid and reveal differs from a normal sequencer.
func TestAuctionPeer(t *testing.T) {
	dir := *auctionPeerDir
	if dir == "" {
		t.Skip("started by auction-check.mjs")
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := filepath.Dir(dir)
	source := filepath.Join(root, "source")
	cfg, err := fixtureMember(dir, filepath.Join(root, "source"), SequencerRole)
	if err != nil {
		t.Fatal(err)
	}
	n, img, err := openNode(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = n.Close() }()
	s := &service{node: n, mu: n.Coordinator(), index: cfg.OperatorIndex}
	s.metrics, err = telemetry.New(ctx, telemetry.Config{}, "sequencer", os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	ctx = s.metrics.Context(ctx)
	if err = s.openHost(cfg, dir); err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if err = s.openRole(ctx, cfg, dir, img); err != nil {
		t.Fatal(err)
	}
	s.pool.Telemetry = s.metrics
	if cfg.Public {
		if err := s.startPublic(ctx, cfg.Config); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stop()
			s.workers.Wait()
			if s.mesh != nil {
				_ = s.mesh.Routing.Close()
			}
		}()
	}
	s.handlers(ctx, false)
	marker := func(action string, h uint64) string { return filepath.Join(root, fmt.Sprintf("%s-%d", action, h)) }
	enabled := func(path string) bool { _, err := os.Stat(path); return err == nil }
	loadProfile := enabled(filepath.Join(root, "load-profile"))
	var firstOpen sync.Map
	s.host.ServeBids(ctx, func(ctx context.Context, id peer.ID, route protocol.SignedRoute, packet *protocol.SignedOpen) (protocol.SignedBid, error) {
		h := packet.Open.Height
		if !enabled(marker("begin", h)) || (h == 5) != (s.index == 2) {
			return protocol.SignedBid{}, errors.New("test bidder abstained")
		}
		if loadProfile {
			window, err := os.ReadFile(marker("begin", h))
			if err != nil || len(window) != 8 || packet.Open.OpenTime < binary.LittleEndian.Uint64(window) {
				return protocol.SignedBid{}, errors.New("open predates saturated window")
			}
			if _, seen := firstOpen.LoadOrStore(h, true); !seen {
				if err := os.WriteFile(marker("first-open", h), packet.Signature[:], 0600); err != nil {
					return protocol.SignedBid{}, err
				}
			}
		}
		b, err := s.receiveOpen(ctx, id, route, packet)
		if err != nil || h != 4 || loadProfile {
			return b, err
		}
		b.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, bytes.Repeat([]byte{0xff}, int(packet.Open.MaxCandidateBytes)))
		b.Bid.Payload = protocol.PayloadCommitment(protocol.Hash(b.Bid.AuctionID), b.Descriptor, nil)
		root, err := dynssz.NewDynSsz(nil).HashTreeRoot(&b.Bid)
		if err != nil {
			return protocol.SignedBid{}, err
		}
		var domain protocol.BlockSigningDomain
		copy(domain[:], "METIS_BID_SIGN")
		digest := protocol.DeriveSignDigest(protocol.HeaderRoot(root), domain)
		sig, err := s.roleKey.SignDigest(ctx, signing.MLDSA65, common.Hash(digest))
		if err != nil {
			return protocol.SignedBid{}, err
		}
		b.Signature = sig
		return b, nil
	})
	s.host.ServeSelections(ctx, func(ctx context.Context, id peer.ID, route protocol.SignedRoute, pkt *p2p.SelectionPacket) (<-chan []byte, error) {
		r := pkt.Record
		h := r.Open.Height
		var input []byte
		if h == 4 && !loadProfile {
			s.mu.Lock()
			err := s.verifyValidator(id, route)
			if err == nil {
				err = n.VerifyPublicAuction(&protocol.PublicAuction{Open: r.Open, OpenSignature: r.OpenSignature, Plan: pkt.Plan, Bids: append([]protocol.SignedBid{{Bid: r.Bid, Signature: r.BidSignature, Descriptor: r.Descriptor}}, r.OtherBids...), Selection: r.Selection, SelectionSignature: r.SelectionSignature, Recovery: r.Body.Recovery})
			}
			s.mu.Unlock()
			if err != nil {
				return nil, err
			}
			input = bytes.Repeat([]byte{0xff}, int(r.Open.MaxCandidateBytes))
		} else {
			var err error
			input, err = s.receiveSelection(ctx, id, route, pkt)
			if err != nil {
				return nil, err
			}
		}
		// The winner can re-fetch the original authorization from the busy
		// Validator without its node coordinator or a public Gossip subscription.
		announcement := protocol.PublicAuction{Open: r.Open, Bids: []protocol.SignedBid{{Bid: r.Bid}}, Selection: r.Selection, SelectionSignature: r.SelectionSignature, Recovery: r.Body.Recovery}
		ref, err := p2p.AuctionReference(&announcement)
		if err != nil {
			return nil, err
		}
		query, err := protocol.MarshalSSZ(&ref)
		if err != nil {
			return nil, err
		}
		raw, err := s.host.Call(ctx, id, p2p.AuctionObject, query)
		if err != nil {
			return nil, err
		}
		var fetched protocol.PublicAuction
		if err = p2p.Decode(raw, &fetched); err != nil {
			return nil, err
		}
		s.mu.Lock()
		err = n.VerifyPublicAuction(&fetched)
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		got, err := p2p.AuctionReference(&fetched)
		if err != nil || got != ref {
			return nil, errors.New("re-fetched authorization differs")
		}
		if loadProfile {
			out := make(chan []byte, 1)
			out <- input
			return out, nil
		}
		if h == 3 && ref.Round == 0 {
			if err = os.WriteFile(marker("live", h), nil, 0600); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if !enabled(marker("recover", h)) || r.Body.Recovery.DecisionRecoveryRound == 0 {
			return nil, errors.New("original delivery interrupted")
		}
		if h == 5 {
			return nil, nil
		} // Remain available throughout the window and withhold the reveal.
		out := make(chan []byte, 1)
		go func() {
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for !enabled(marker("release", h)) {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
			out <- input
		}()
		return out, nil
	})
	if s.pool != nil {
		rpc, err := s.serveRPC(ctx, dir, cfg.RPC)
		if err != nil {
			t.Fatal(err)
		}
		defer rpc()
	}
	admin, err := s.serveAdmin(ctx, cfg.AdminPort)
	if err != nil {
		t.Fatal(err)
	}
	defer admin()
	if err = s.operate(ctx, false); err != nil && ctx.Err() == nil {
		t.Fatal(err)
	}
}
