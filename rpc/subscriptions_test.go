package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/testkeys"
	"github.com/metisl2/metis/storage"
)

func TestPublishedSubscriptions(t *testing.T) {
	history, criteria := logFixture(t, 4, 2)
	for _, transport := range []string{"ws", "ipc"} {
		t.Run(transport, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var delivery sync.Mutex
			var events Subscriptions
			api := &subscriptionAPI{read: func() historyView {
				delivery.Lock()
				defer delivery.Unlock()
				return logRPCView{chain: history.chain()}
			}, events: &events}
			var client *gethrpc.Client
			var err error
			if transport == "ws" {
				srv := gethrpc.NewServer()
				if err := srv.RegisterName("eth", api); err != nil {
					t.Fatal(err)
				}
				httpd := httptest.NewServer(srv.WebsocketHandler(nil))
				defer httpd.Close()
				defer srv.Stop()
				client, err = gethrpc.DialContext(ctx, "ws"+strings.TrimPrefix(httpd.URL, "http"))
			} else {
				path := filepath.Join(t.TempDir(), "s")
				ln, srv, err := gethrpc.StartIPCEndpoint(path, []gethrpc.API{{Namespace: "eth", Service: api}})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = ln.Close() }()
				defer srv.Stop()
				client, err = gethrpc.DialIPC(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			defer events.Wait()
			defer client.Close()
			heads := make(chan *types.Header, 4)
			logs := make(chan *types.Log, 4)
			headSub, err := client.EthSubscribe(ctx, heads, "newHeads")
			if err != nil {
				t.Fatal(err)
			}
			logSub, err := client.EthSubscribe(ctx, logs, "logs", struct {
				Address []common.Address `json:"address"`
				Topics  [][]common.Hash  `json:"topics"`
			}{criteria.Addresses, criteria.Topics})
			if err != nil {
				t.Fatal(err)
			}
			events.Publish(0, 1)
			events.Publish(1, 2)
			for _, height := range []uint64{1, 2} {
				select {
				case h := <-heads:
					if h.Hash() != history.GetCanonicalHash(height) {
						t.Fatal("unexpected head", h.Number)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				select {
				case l := <-logs:
					if l.BlockHash != history.GetCanonicalHash(height) || l.Index != 1 || len(l.Data) != 1 || uint64(l.Data[0]) != height {
						t.Fatal("unexpected receipt log", l)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			logSub.Unsubscribe()
			events.Publish(2, 3)
			select {
			case h := <-heads:
				if h.Number.Uint64() != 3 {
					t.Fatal(h.Number)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case l := <-logs:
				t.Fatal("log after unsubscribe", l)
			default:
			}
			// Pause the delivery worker so its queue cannot drain. Installation
			// must finish enqueueing and the remote client must observe connection loss.
			delivery.Lock()
			for range subscriptionQueueBlocks + 2 {
				events.Publish(3, 4)
			}
			delivery.Unlock()
			select {
			case err := <-headSub.Err():
				if err == nil {
					t.Fatal("overflow ended silently")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestBatchedSubscriptions(t *testing.T) {
	history, _ := logFixture(t, 131, 2)
	for _, scenario := range []string{"ordered delivery", "queue boundary", "queue overflow", "unsubscribe during delivery"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var events Subscriptions
				srv := gethrpc.NewServer()
				api := &subscriptionAPI{read: func() historyView { return logRPCView{chain: history.chain()} }, events: &events}
				if err := srv.RegisterName("eth", api); err != nil {
					t.Fatal(err)
				}
				conn, remote := net.Pipe()
				defer events.Wait()
				defer srv.Stop()
				defer func() { _ = remote.Close() }()
				go srv.ServeCodec(gethrpc.NewCodec(conn), 0)
				_, err := io.WriteString(remote, `[{"id":1,"jsonrpc":"2.0","method":"eth_subscribe","params":["newHeads"]},{"id":2,"jsonrpc":"2.0","method":"eth_subscribe","params":["logs",{}]}]`)
				if err != nil {
					t.Fatal(err)
				}
				// Withhold the batch response until both subscriptions have installed.
				synctest.Wait()
				events.Publish(0, 2)
				synctest.Wait()
				last := 2
				if scenario == "queue boundary" {
					// E1 and E2 are in flight. With 127 pending blocks the
					// next publication can still cross the 128-block limit.
					events.Publish(2, 129)
					events.Publish(129, 131)
					last = 131
				}
				if scenario == "queue overflow" {
					events.Publish(2, 130)
					healthy := gethrpc.DialInProc(srv)
					defer healthy.Close()
					heads := make(chan *types.Header, 1)
					if _, err := healthy.EthSubscribe(t.Context(), heads, "newHeads"); err != nil {
						t.Fatal(err)
					}
					events.Publish(130, 131)
					synctest.Wait()
					select {
					case h := <-heads:
						if h.Number.Uint64() != 131 {
							t.Fatalf("healthy client received E%d", h.Number)
						}
					default:
						t.Fatal("slow connection blocked healthy client")
					}
					// Reading releases the blocked response write so shutdown can drain.
					_, err := io.Copy(io.Discard, remote)
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				dec := json.NewDecoder(remote)
				var batch []struct{ Result string }
				if err := dec.Decode(&batch); err != nil || len(batch) != 2 {
					t.Fatalf("subscribe response %v: %v", batch, err)
				}
				if scenario == "unsubscribe during delivery" {
					var head json.RawMessage
					if err := dec.Decode(&head); err != nil {
						t.Fatal(err)
					}
					// The first receipt log is now in flight. Let Geth process the
					// unsubscribe before completing that write on the pipe.
					synctest.Wait()
					events.mu.Lock()
					var unsubscribed <-chan error
					for _, stream := range events.clients {
						unsubscribed = stream.subscribers[1].sub.Err()
					}
					events.mu.Unlock()
					if _, err := fmt.Fprintf(remote, `{"jsonrpc":"2.0","id":3,"method":"eth_unsubscribe","params":[%q]}`, batch[1].Result); err != nil {
						t.Fatal(err)
					}
					if err := <-unsubscribed; err != nil {
						t.Fatal(err)
					}
					// The second head bounds the observation after cancellation.
					var logs, replies, heads int
					for replies == 0 || heads == 0 {
						var msg struct {
							ID     int
							Result bool
							Params struct{ Subscription string }
						}
						if err := dec.Decode(&msg); err != nil {
							t.Fatal(err)
						}
						if msg.ID == 3 && msg.Result {
							replies++
						} else if msg.Params.Subscription == batch[1].Result {
							logs++
						} else if msg.Params.Subscription == batch[0].Result {
							heads++
						} else {
							t.Fatalf("unexpected response %+v", msg)
						}
					}
					if logs != 1 || replies != 1 {
						t.Fatalf("after unsubscribe: %d logs, %d replies", logs, replies)
					}
					return
				}
				for i := 1; i <= last; i++ {
					height := fmt.Sprintf("0x%x", i)
					for _, subscription := range []int{0, 1, 1} {
						var event struct {
							Params struct {
								Subscription string
								Result       struct{ Number, BlockNumber string }
							}
						}
						if err := dec.Decode(&event); err != nil {
							t.Fatal(err)
						}
						number := event.Params.Result.Number
						if subscription == 1 {
							number = event.Params.Result.BlockNumber
						}
						if event.Params.Subscription != batch[subscription].Result || number != height {
							t.Fatalf("out-of-order event: %+v, want subscription %d height %s", event.Params, subscription, height)
						}
					}
				}
			})
		})
	}
}

// Run the same wire calls against Geth's registered filter service and Metis.
func TestLogFiltersAgainstGeth(t *testing.T) {
	stack, err := node.New(&node.Config{P2P: p2p.Config{NoDiscovery: true, NoDial: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stack.Close() }()
	cfg := ethconfig.Defaults
	backend, err := eth.New(stack, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	system := filters.NewFilterSystem(backend.APIBackend, filters.Config{LogQueryLimit: 100})
	stack.RegisterAPIs([]gethrpc.API{{Namespace: "eth", Service: filters.NewFilterAPI(system)}})
	if err := stack.Start(); err != nil {
		t.Fatal(err)
	}
	ref := stack.Attach()
	defer ref.Close()

	history, _ := logFixture(t, 1, 2)
	read := func() historyView { return logRPCView{chain: history.chain()} }
	var events Subscriptions
	defer events.Wait()
	srv := gethrpc.NewServer()
	defer srv.Stop()
	for _, api := range []any{&ethAPI{read: read}, &subscriptionAPI{read: read, events: &events}} {
		if err := srv.RegisterName("eth", api); err != nil {
			t.Fatal(err)
		}
	}
	local := gethrpc.DialInProc(srv)
	defer local.Close()
	addresses := make([]common.Address, 101)
	for _, tc := range []struct {
		name string
		args []any
		code int
	}{
		{"missing", nil, -32602},
		{"null", []any{nil}, -32602},
		{"empty object", []any{map[string]string{}}, 0},
		{"at limit", []any{map[string][]common.Address{"address": addresses[:100]}}, 0},
		{"above limit", []any{map[string][]common.Address{"address": addresses}}, -32000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, client := range []*gethrpc.Client{ref, local} {
				var result []types.Log
				queryErr := client.CallContext(t.Context(), &result, "eth_getLogs", tc.args...)
				args := append([]any{"logs"}, tc.args...)
				sub, subErr := client.EthSubscribe(t.Context(), make(chan types.Log), args...)
				if sub != nil {
					sub.Unsubscribe()
				}
				for _, err := range []error{queryErr, subErr} {
					var rpcErr gethrpc.Error
					if (err == nil) != (tc.code == 0) || (err != nil && (!errors.As(err, &rpcErr) || rpcErr.ErrorCode() != tc.code)) {
						t.Fatalf("expected RPC code %d, got %v", tc.code, err)
					}
				}
			}
		})
	}
	// Metis can start above zero. Its permanent execution history begins at Genesis.
	nonzero := &subscriptionAPI{read: func() historyView {
		return logRPCView{chain: execution.NewChain(history, storage.NewExecution(history.db, nil), nil, 41, testkeys.Schedule)}
	}, events: &events}
	if err := srv.RegisterName("eth", nonzero); err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{"0x28", "0x29", "earliest"} {
		sub, err := local.EthSubscribe(t.Context(), make(chan types.Log), "logs", map[string]string{"fromBlock": from})
		if sub != nil {
			sub.Unsubscribe()
		}
		if (err != nil) != (from == "0x28") {
			t.Fatalf("fromBlock %s: %v", from, err)
		}
	}
}

// A large atomic install uses one cursor. Subscriptions that arrive while it
// is being read begin with the next publication, even on the same connection.
func TestSubscriptionRangeCursor(t *testing.T) {
	const through = 1024
	history, _ := logFixture(t, through+1, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var events Subscriptions
	defer events.Wait()
	srv := gethrpc.NewServer()
	defer srv.Stop()
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	api := &subscriptionAPI{events: &events, read: func() historyView {
		once.Do(func() {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		})
		return logRPCView{chain: history.chain()}
	}}
	if err := srv.RegisterName("eth", api); err != nil {
		t.Fatal(err)
	}
	client := gethrpc.DialInProc(srv)
	defer client.Close()
	defer cancel()
	subscribe := func() <-chan *types.Header {
		heads := make(chan *types.Header, through+1)
		if _, err := client.EthSubscribe(ctx, heads, "newHeads"); err != nil {
			t.Fatal(err)
		}
		return heads
	}
	first := subscribe()
	events.Publish(0, through)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	late := subscribe()
	events.Publish(through, through+1)
	close(resume)
	expect := func(ch <-chan *types.Header, want uint64) {
		t.Helper()
		select {
		case h := <-ch:
			if h.Number.Uint64() != want {
				t.Fatalf("head E%d, want E%d", h.Number, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for i := uint64(1); i <= through+1; i++ {
		expect(first, i)
	}
	expect(late, through+1)
}
