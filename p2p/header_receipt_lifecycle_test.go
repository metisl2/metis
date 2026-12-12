package p2p

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/protocol"
)

type receiptOutcome struct{ id, reason string }
type receiptOutcomes struct {
	headerReceiptTracer
	done chan receiptOutcome
}

func (t receiptOutcomes) DuplicateMessage(m *pubsub.Message) {
	t.headerReceiptTracer.DuplicateMessage(m)
	t.done <- receiptOutcome{m.ID, "duplicate"}
}
func (t receiptOutcomes) RejectMessage(m *pubsub.Message, reason string) {
	t.headerReceiptTracer.RejectMessage(m, reason)
	t.done <- receiptOutcome{m.ID, reason}
}

func TestPublicHeaderValidationLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	net := mocknet.New()
	defer func() { _ = net.Close() }()
	gateway, err := net.GenPeer()
	if err != nil {
		t.Fatal(err)
	}
	const topic = "/test/public/block/1"
	id := func(raw []byte) string { return string(raw) }
	mesh := PublicMesh{headers: headerIngress{limit: 3, perPeer: 3, id: id}}
	events := receiptOutcomes{headerReceiptTracer{topic, &mesh.headers}, make(chan receiptOutcome, 16)}
	var head atomic.Uint64
	router := pubsub.DefaultGossipSubRouter(gateway)
	makeHeader := func(height, sequence uint64) []byte {
		t.Helper()
		raw, err := protocol.MarshalSSZ(&protocol.SignedHeader{Header: protocol.ResultHeader{Height: height, Time: sequence}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	future := makeHeader(2, 1)
	workerHold, queued, excess := makeHeader(2, 2), makeHeader(2, 3), makeHeader(2, 4)
	topicHold, throttled := makeHeader(2, 5), makeHeader(2, 6)
	workerBusy, workerResume := make(chan struct{}), make(chan struct{})
	topicBusy, topicResume := make(chan struct{}), make(chan struct{})
	releaseWorker := sync.OnceFunc(func() { close(workerResume) })
	releaseTopic := sync.OnceFunc(func() { close(topicResume) })
	defer releaseWorker()
	defer releaseTopic()
	// One worker and one queue slot let a single ordinary queued header
	// occupy capacity. No scheduler delays or network load are required.
	inline := func(ctx context.Context, _ peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		if bytes.Equal(m.Data, workerHold) {
			close(workerBusy)
			select {
			case <-workerResume:
			case <-ctx.Done():
			}
			return pubsub.ValidationReject
		}
		return pubsub.ValidationAccept
	}
	opts := []pubsub.Option{pubsub.WithNoAuthor(), pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign), pubsub.WithFloodPublish(true),
		pubsub.WithMessageIdFn(func(m *pb.Message) string { return id(m.Data) })}
	recv, err := pubsub.NewGossipSubWithRouter(ctx, gateway, router, append(slices.Clone(opts), router.WithDefaultTagTracer(),
		pubsub.WithAppSpecificRpcInspector(mesh.headers.inspector(topic, router, head.Load)),
		pubsub.WithRawTracer(events), pubsub.WithValidateQueueSize(1), pubsub.WithValidateWorkers(1),
		pubsub.WithDefaultValidator(inline, pubsub.WithValidatorInline(true)))...)
	if err != nil {
		t.Fatal(err)
	}
	private, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := testkeys.Key{Private: private}
	accepted := make(chan time.Time, 1)
	validate := func(ctx context.Context, _ peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		if bytes.Equal(m.Data, topicHold) {
			close(topicBusy)
			select {
			case <-topicResume:
			case <-ctx.Done():
			}
		}
		var got protocol.SignedHeader
		if err := protocol.UnmarshalSSZ(&got, m.Data); err != nil {
			return pubsub.ValidationReject
		}
		if len(got.Signature) > 0 {
			received := m.ValidatorData.(time.Time)
			if err := consensus.CheckReceiptTime(got.Header.Time, uint64(received.Unix())); err != nil {
				t.Error(err)
				return pubsub.ValidationIgnore
			}
			if err := protocol.VerifySignature(protocol.SignaturePolicyFor(testkeys.Profile), protocol.ResultSigning, &got.Header, got.Signature, key.PublicKey()); err != nil {
				t.Error(err)
				return pubsub.ValidationReject
			}
			accepted <- received
			return pubsub.ValidationAccept
		}
		return pubsub.ValidationIgnore
	}
	if err := recv.RegisterTopicValidator(topic, mesh.headers.validator(gateway.ID(), validate), pubsub.WithValidatorConcurrency(1)); err != nil {
		t.Fatal(err)
	}
	in, err := recv.Join(topic, pubsub.WithTopicMessageIdFn(mesh.headers.messageID))
	if err != nil {
		t.Fatal(err)
	}
	sub, err := in.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	// Independent publishers can supply the same signed bytes through normal
	// topic APIs, including after the gateway's installed head advances.
	sender := func() *pubsub.Topic {
		t.Helper()
		h, err := net.GenPeer()
		if err != nil {
			t.Fatal(err)
		}
		ps, err := pubsub.NewGossipSub(ctx, h, opts...)
		if err != nil {
			t.Fatal(err)
		}
		out, err := ps.Join(topic)
		if err != nil {
			t.Fatal(err)
		}
		subscription, err := out.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(subscription.Cancel)
		if _, err = net.LinkPeers(h.ID(), gateway.ID()); err != nil {
			t.Fatal(err)
		}
		if _, err = net.ConnectPeers(h.ID(), gateway.ID()); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first, second := sender(), sender()
	send := func(out *pubsub.Topic, raw []byte) {
		t.Helper()
		if err := out.Publish(ctx, raw, pubsub.WithReadiness(pubsub.MinTopicSize(1))); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// Different workers can finish in either order.
	seen := map[receiptOutcome]bool{}
	outcome := func(raw []byte, reason string) {
		t.Helper()
		want := receiptOutcome{id(raw), reason}
		for !seen[want] {
			select {
			case event := <-events.done:
				seen[event] = true
			case <-ctx.Done():
				t.Fatalf("waiting for %s, observed %v", reason, seen)
			}
		}
		delete(seen, want)
	}
	checkSlots := func(want int) {
		t.Helper()
		mesh.headers.mu.Lock()
		defer mesh.headers.mu.Unlock()
		charged := 0
		for _, n := range mesh.headers.byPeer {
			charged += n
		}
		if len(mesh.headers.pending) != want || charged != want {
			t.Fatalf("pending=%d charged=%d want=%d", len(mesh.headers.pending), charged, want)
		}
	}
	send(first, future)
	outcome(future, pubsub.RejectValidationIgnored)
	head.Store(1)
	send(second, future)
	outcome(future, "duplicate")
	checkSlots(0)

	send(first, workerHold)
	wait(workerBusy)
	send(first, queued)
	send(first, excess)
	outcome(excess, pubsub.RejectValidationQueueFull)
	checkSlots(2)
	releaseWorker()
	outcome(workerHold, pubsub.RejectValidationFailed)
	outcome(queued, pubsub.RejectValidationIgnored)
	checkSlots(0)

	send(first, topicHold)
	wait(topicBusy)
	original, _ := mesh.headers.gossipReceipt(id(topicHold))
	send(second, throttled)
	outcome(throttled, pubsub.RejectValidationThrottled)
	checkSlots(1)
	if got := mesh.PublicationReceipt(topicHold, time.Now()); original.IsZero() || !got.Equal(original) {
		t.Fatal("lost queued first receipt", got, original)
	}
	releaseTopic()
	outcome(topicHold, pubsub.RejectValidationIgnored)
	checkSlots(0)
	header := protocol.SignedHeader{Header: protocol.ResultHeader{Height: 2, Time: uint64(time.Now().Unix())}}
	digest, err := protocol.SigningDigest(protocol.ResultSigning, &header.Header)
	if err != nil {
		t.Fatal(err)
	}
	header.Signature, err = key.SignDigest(ctx, common.Hash(digest))
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := protocol.MarshalSSZ(&header)
	if err != nil {
		t.Fatal(err)
	}
	send(second, healthy)
	msg, err := sub.Next(ctx)
	if err != nil || !bytes.Equal(msg.GetData(), healthy) {
		t.Fatal("healthy header did not propagate", err)
	}
	if (<-accepted).IsZero() {
		t.Fatal("healthy header missing arrival")
	}
	checkSlots(0)
}
