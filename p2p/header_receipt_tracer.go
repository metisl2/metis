package p2p

import (
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// GossipSub reports queue-full, throttled and duplicate deliveries even when
// no application validator ran. Other topics have independent admission.
type headerReceiptTracer struct {
	topic   string
	ingress *headerIngress
}

func (t headerReceiptTracer) DuplicateMessage(m *pubsub.Message) {
	if m.GetTopic() == t.topic {
		t.ingress.completed(m)
	}
}
func (t headerReceiptTracer) RejectMessage(m *pubsub.Message, _ string) {
	if m.GetTopic() == t.topic {
		t.ingress.completed(m)
	}
}

func (headerReceiptTracer) DeliverMessage(*pubsub.Message)                       {}
func (headerReceiptTracer) OnNewOutboundStream(peer.ID, protocol.ID)             {}
func (headerReceiptTracer) OnClosedOutboundStream(peer.ID)                       {}
func (headerReceiptTracer) Join(string)                                          {}
func (headerReceiptTracer) Leave(string)                                         {}
func (headerReceiptTracer) Graft(peer.ID, string)                                {}
func (headerReceiptTracer) Prune(peer.ID, string)                                {}
func (headerReceiptTracer) ValidateMessage(*pubsub.Message)                      {}
func (headerReceiptTracer) ThrottlePeer(peer.ID)                                 {}
func (headerReceiptTracer) RecvRPC(*pubsub.RPC)                                  {}
func (headerReceiptTracer) SendRPC(*pubsub.RPC, peer.ID)                         {}
func (headerReceiptTracer) SendRPCCompleted(*pubsub.RPC, peer.ID, time.Duration) {}
func (headerReceiptTracer) DropRPC(*pubsub.RPC, peer.ID)                         {}
func (headerReceiptTracer) UndeliverableMessage(*pubsub.Message)                 {}
