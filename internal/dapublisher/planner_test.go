package dapublisher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/internal/jsonfile"
	preparedapi "github.com/metisl2/metis/internal/prepared"
	"github.com/metisl2/metis/internal/signing"
	"github.com/metisl2/metis/internal/signing/keystore"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/txmanager"
)

func TestPublicationReasons(t *testing.T) {
	for err, want := range map[error]string{errOutsidePermission: "permission", errPermission: "permission", txmanager.ErrFeeCap: "fee_cap", txmanager.ErrBalance: "balance", context.DeadlineExceeded: "unavailable"} {
		if got := publicationReason(err); got != want {
			t.Errorf("%v: %s, want %s", err, got, want)
		}
	}
}

func TestBranchPublicationLimit(t *testing.T) {
	chain := *params.AllDevChainProtocolChanges
	chain.BlobScheduleConfig = &params.BlobScheduleConfig{Prague: &params.BlobConfig{Target: 2, Max: 4, UpdateFraction: 1}}
	a := publicationAction{publicationRound: &publicationRound{account: &account{}, view: settlementView{Chain: &chain, Head: &types.Header{}}}}
	a.task = &publicationObservation{BatchHashes: make([]common.Hash, 9)}
	if publicationReason(a.checkCapacity()) != "blob_capacity" {
		t.Fatal("six Blobs exceed block limit")
	}
	a.task.GroupIndex = 1
	if err := a.checkCapacity(); err != nil {
		t.Fatal(err)
	}
	chain.BlobScheduleConfig.Prague.Max = 9
	a.task.GroupIndex = 0
	if err := a.checkCapacity(); err != nil {
		t.Fatal(err)
	}
}

type rangeRPC struct {
	peerReads  atomic.Int32
	finalReads atomic.Int32
	*versionReceiptRPC
	missing     map[common.Hash]bool
	mask        big.Int
	unfinalized bool
	stallFinal  <-chan struct{}
	peers       map[common.Hash]*types.Transaction
}

func (r *rangeRPC) advance() {
	prev := r.GetBlockByNumber("latest", false)
	r.priorHead = prev
	r.head = types.CopyHeader(prev)
	r.head.ParentHash = prev.Hash()
	r.head.Number = new(big.Int).Add(prev.Number, big.NewInt(1))
	r.head.Time += 3
	r.head.BaseFee = big.NewInt(2)
}

func (r *rangeRPC) GetBlockByNumber(ref string, full bool) *types.Header {
	if r.unfinalized && (ref == "finalized" || ref == "0x9") {
		h := (publisherRPC{}).GetBlockByNumber("latest", false)
		h.Number = big.NewInt(9)
		return h
	}
	return r.versionReceiptRPC.GetBlockByNumber(ref, full)
}
func (r *rangeRPC) Call(call struct{ Input hexutil.Bytes }, v json.RawMessage) hexutil.Bytes {
	if len(call.Input) > 4 {
		if r.missing[common.BytesToHash(call.Input[4:])] {
			return common.Hash{}.Bytes()
		}
		if r.unfinalized {
			var ref rpc.BlockNumberOrHash
			if json.Unmarshal(v, &ref) == nil && ref.BlockHash != nil && *ref.BlockHash == r.GetBlockByNumber("finalized", false).Hash() {
				if r.stallFinal != nil {
					r.finalReads.Add(1)
					<-r.stallFinal
				}
				return common.Hash{}.Bytes()
			}
		}
		return common.BigToHash(&r.mask).Bytes()
	}
	return r.versionReceiptRPC.Call(call, v)
}
func (r *rangeRPC) GetTransactionByHash(h common.Hash) (json.RawMessage, error) {
	if tx := r.peers[h]; tx != nil {
		r.peerReads.Add(1)
		peer := *r.versionReceiptRPC
		peer.external = tx
		return peer.GetTransactionByHash(h)
	}
	return r.versionReceiptRPC.GetTransactionByHash(h)
}

func TestPublisherRanges(t *testing.T) {
	t.Chdir("../..")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := crypto.GenerateKey()
	check(err)
	dir := t.TempDir()
	signer := signing.WorkingKey{Sender: crypto.PubkeyToAddress(key.PublicKey), KeystoreFile: filepath.Join(dir, "key"), PasswordFile: filepath.Join(dir, "password")}
	check(keystore.Save(signer.KeystoreFile, key, []byte("test"), keystore.LightKDFParams()))
	check(os.WriteFile(signer.PasswordFile, []byte("test"), 0600))
	var blobs [9]kzg4844.Blob
	var hashes []common.Hash
	for j := range blobs {
		blobs[j][2] = byte(j % 7) // two positions share the same versioned hash
		c, e := kzg4844.BlobToCommitment(&blobs[j])
		check(e)
		hashes = append(hashes, types.NewBlobTxSidecar(types.BlobSidecarVersion0, nil, []kzg4844.Commitment{c}, nil).BlobHashes()...)
	}
	m := da.BatchManifest{StartHeight: 1, EndHeight: 1, LastBlockID: common.Hash{9}, NetworkInstanceID: common.Hash{17}, EncodedLength: 8*da.BlobCapacity + 2, BlobHashesRoot: da.BlobHashRoot(hashes)}
	id, err := m.ID()
	check(err)
	prepared := da.Prepared{ID: id, Manifest: m, BlobVersionedHashes: hashes}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var index int
		if _, e := fmt.Sscanf(r.URL.Path, "/batches/"+id.Hex()+"/blobs/%d", &index); e == nil {
			_, _ = w.Write(blobs[index][:])
			return
		}
		if r.URL.Path != "/batches/"+id.Hex() {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(prepared)
	}))
	defer api.Close()
	t.Run("substituted Prepared member", func(t *testing.T) {
		wrong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var index int
			if _, e := fmt.Sscanf(r.URL.Path, "/batches/"+id.Hex()+"/blobs/%d", &index); e != nil {
				http.NotFound(w, r)
				return
			}
			if index == 4 {
				index = 5
			}
			_, _ = w.Write(blobs[index][:])
		}))
		defer wrong.Close()
		if _, _, e := readPublication(t.Context(), preparedapi.Remote(wrong.URL), prepared, 0, false); e == nil {
			t.Fatal("accepted substituted interior Blob")
		}
	})
	contract, err := registryABI()
	check(err)
	event := contract.Events["DAPublished"]
	task := Task{BatchID: id, GroupIndex: 1}
	type fixture struct {
		server  *rpc.Server
		a       *publicationRound
		backend *rangeRPC
		permit  Permission
		root    string
		open    func()
		write   func(string, any)
		check   func(error)
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx := t.Context()
		backend := &rangeRPC{versionReceiptRPC: &versionReceiptRPC{accept: true, receipts: make(map[common.Hash]*types.Receipt)}, peers: make(map[common.Hash]*types.Transaction)}
		server := rpc.NewServer()
		t.Cleanup(server.Stop)
		check(server.RegisterName("eth", backend))
		client := ethclient.NewClient(rpc.DialInProc(server))
		t.Cleanup(client.Close)
		head := backend.GetBlockByNumber("latest", false)
		domain := txmanager.Domain{Genesis: head.Hash(), ChainID: big.NewInt(777), Sender: signer.Sender, AllowReorg: true}
		v := txmanager.View{Block: head}
		root := t.TempDir()
		check(txmanager.Initialize(ctx, root, domain, client, v))
		view := settlementView{Head: head, Network: m.NetworkInstanceID, Chain: params.AllDevChainProtocolChanges, ProxyCodeHash: crypto.Keccak256Hash([]byte{7})}
		view.GenesisHash, view.ChainID, view.Address, view.Instance = domain.Genesis, "777", common.Address{3}, common.Hash{17}
		budget := big.NewInt(1e9)
		cfg := Configuration{Domain: domain, DailyBudgetWei: budget, MinBalanceWei: new(big.Int), Prepared: api.URL, TaskDirectory: filepath.Join(root, "queue"), Network: "test", Route: "test"}
		a := publicationRound{account: &account{client: client, permit: filepath.Join(root, "permit"), Configuration: cfg}, view: view}
		open := func() {
			var e error
			a.manager, e = txmanager.Open(root, domain, client, signer)
			check(e)
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
				return v, txmanager.ErrArchive
			}
		}
		open()
		t.Cleanup(func() { _ = a.manager.Close() })
		first, last := uint32(0), uint32(1)
		permit := Permission{Target: view.SettlementTarget, Authorization: common.Hash{1}, FirstGroup: &first, LastGroup: &last, GasLimit: 1000000, FeeCapWei: budget, TipCapWei: budget, BlobFeeCapWei: budget, MaxNetworkFeeWei: budget, CumulativeBudgetWei: budget, Expires: time.Now().Add(time.Hour), AllowRebroadcast: true}
		write := func(path string, x any) { raw, e := json.Marshal(x); check(e); check(os.WriteFile(path, raw, 0600)) }

		return fixture{server, &a, backend, permit, root, open, write, check}
	}
	newMonitor := func(t *testing.T, root string) *telemetry.Worker {
		t.Helper()
		monitor, err := telemetry.StartWorker("", filepath.Join(root, "worker.json"), "publisher")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { monitor.Close() })
		return monitor
	}
	checkPendingStatus := func(t *testing.T, f fixture, monitor *telemetry.Worker, result error, want *batchTimes) {
		t.Helper()
		f.check(f.a.publishStatus(monitor, result))
		status, err := jsonfile.Read[struct {
			Task struct {
				Progress struct {
					Known         bool
					OldestPending json.RawMessage
				}
			}
		}](filepath.Join(f.root, "worker.json"))
		f.check(err)
		p := status.Task.Progress
		if !p.Known || (p.OldestPending == nil) != (want == nil) {
			t.Fatalf("unexpected publication progress, known=%t OldestPending=%s", p.Known, p.OldestPending)
		}
		if want != nil {
			var got batchTimes
			f.check(json.Unmarshal(p.OldestPending, &got))
			if got != *want {
				t.Fatalf("OldestPending = %+v, want %+v", got, *want)
			}
		}
	}
	for _, reason := range []string{"no permit", "balance unavailable", "wrong permission mode", "rotation"} {
		for _, pending := range []bool{false, true} {
			t.Run(fmt.Sprintf("observe %s pending=%t", reason, pending), func(t *testing.T) {
				f := setup(t)
				a, ctx := f.a, t.Context()
				f.write(a.permit, f.permit)
				request := Task{BatchID: id}
				if pending {
					if err := a.process(ctx, request, 0, nil); !errors.Is(err, txmanager.ErrArchive) {
						t.Fatal("expected a signed transaction blocked on archive", err)
					}
				}
				before, err := a.manager.Snapshot(0, nil)
				f.check(err)
				prior := a.position(id, 0)
				f.check(prior.load(a.manager))
				f.check(a.manager.Close())
				key := &openingHook{WorkingKey: signer, hook: func() { t.Error("observer opened signer") }}
				a.manager, err = txmanager.Open(f.root, a.Domain, a.client, key)
				f.check(err)
				switch reason {
				case "no permit":
					a.permit = ""
					f.check(a.process(ctx, request, 0, nil))
				case "balance unavailable":
					f.backend.balanceErr = errors.New(reason)
					var after string
					if err := a.round(ctx, &request, &after, newMonitor(t, f.root)); err == nil || !strings.Contains(err.Error(), reason) {
						t.Fatal("balance error lost", err)
					}
				case "wrong permission mode":
					f.permit.Indexed = true
					f.write(a.permit, f.permit)
					if err := a.process(ctx, request, 0, nil); !errors.Is(err, errPermission) {
						t.Fatal("expected mode mismatch", err)
					}
				case "rotation":
					f.check(a.watch(ctx, request, 0, nil))
				}
				f.check(a.manager.Close())
				f.open()
				o := a.position(id, 0)
				f.check(o.load(a.manager))
				next, err := a.manager.NextTask("")
				f.check(err)
				if next != o.key() || !o.LastCheckedAt.After(prior.LastCheckedAt) || !slices.Equal(o.BatchHashes, hashes) {
					t.Fatal("observation did not survive restart", next, o.LastCheckedAt)
				}
				state, err := a.manager.Snapshot(0, nil)
				f.check(err)
				t.Logf("head=%s group=%d authority=%s versions=%v opens=%d signing=%d sends=%d pending=%d reserved=%s->%s wei",
					a.view.Head.Hash(), o.GroupIndex, o.Authorization, o.SignedVersions, key.opens, key.calls, f.backend.broadcasts, state.Pending, before.ReservedWei, state.ReservedWei)
				if o.Authorization != prior.Authorization || !slices.Equal(o.SignedVersions, prior.SignedVersions) {
					t.Fatal("observation changed signing authority or versions", prior.Authorization, prior.SignedVersions)
				}
				if key.opens != 0 || key.calls != 0 || f.backend.broadcasts != 0 || state.Pending != before.Pending || state.ReservedWei != before.ReservedWei {
					t.Fatal("observation changed exposure", key.opens, key.calls, f.backend.broadcasts, before, state)
				}
			})
		}
	}
	for _, branch := range []string{"stable", "replacement", "fork until timeout", "fork until retry", "same round fork", "sparse", "cancel fork"} {
		t.Run("all peer publications "+branch, func(t *testing.T) {
			f := setup(t)
			a, b := f.a, f.backend
			b.unfinalized = true
			// One wrapper transaction publishes identical hashes at two
			// offsets. The remaining transactions each publish up to six.
			ordered := make([]common.Hash, da.MaxBatchBlobs)
			for i := range ordered {
				ordered[i] = common.Hash{1, byte(i)}
			}
			copy(ordered[6:12], ordered[:6])
			manifest := m
			manifest.EncodedLength = da.MaxBatchBlobs * da.BlobCapacity
			manifest.BlobHashesRoot = da.BlobHashRoot(ordered)
			batch, err := manifest.ID()
			f.check(err)
			first := a.position(batch, 0)
			first.bindIndex(manifest, ordered, time.Now())
			f.check(first.save(a.manager))
			*f.permit.FirstGroup, *f.permit.LastGroup = 0, 42
			f.write(a.permit, f.permit)
			var want []carrier
			populate := func(head *types.Header, base uint64) {
				b.logs = nil
				want = nil
				for i := uint32(0); i < 256; {
					n := min(uint32(6), 256-i)
					g := i / 6
					tx := types.NewTx(&types.BlobTx{ChainID: uint256.NewInt(777), Nonce: base + uint64(i), To: a.view.Address, BlobHashes: ordered[i : i+n]})
					if g == 1 {
						tx = b.peers[want[0].TxHash]
					}
					h := tx.Hash()
					b.peers[h] = tx
					data, e := event.Inputs.NonIndexed().Pack(g)
					f.check(e)
					log := types.Log{Index: uint(g), Address: a.view.Address, Topics: []common.Hash{event.ID, batch}, Data: data, TxHash: h, BlockHash: head.Hash(), BlockNumber: 10}
					b.logs = append(b.logs, log)
					if b.receipts[h] == nil {
						b.receipts[h] = &types.Receipt{Status: 1, TxHash: h, BlockHash: head.Hash(), BlockNumber: head.Number}
					}
					b.receipts[h].Logs = append(b.receipts[h].Logs, &log)
					span := BlobRange{i, n}
					want = append(want, carrier{span, g, h, 10, false})
					i += n
				}
			}
			populate(a.view.Head, 0)
			wrapper := b.receipts[want[0].TxHash]
			slices.Reverse(wrapper.Logs)
			group := a.position(batch, 1)
			f.check(group.load(a.manager))
			// Two identical groups share one transaction, but g=0 alone cannot confirm g=1.
			p := group.frozenPosition()
			other := *wrapper.Logs[1]
			for _, data := range [][]byte{other.Data, common.BigToHash(big.NewInt(6)).Bytes(), make([]byte, 64)} {
				other.Data = data
				if p.matchesReceipt(event, &types.Receipt{Logs: []*types.Log{&other, &other}}) {
					t.Fatal("accepted another group or old extent", data)
				}
			}
			if !p.matchesReceipt(event, wrapper) {
				t.Fatal("missed wrapper group")
			}
			originalLogs, originalCarriers := b.logs, want
			temporary := branch == "same round fork" || branch == "cancel fork" || branch == "fork until timeout" || branch == "fork until retry"
			originalBlock := a.view.Head
			if temporary {
				b.priorHead = originalBlock
				b.head = types.CopyHeader(originalBlock)
				b.head.Number = big.NewInt(11)
				b.head.ParentHash = originalBlock.Hash()
				a.view.Head = b.head
			}
			b.mask.SetBytes(bytes.Repeat([]byte{255}, 32))
			if branch == "sparse" {
				b.mask.AndNot(&b.mask, big.NewInt(63))
			}
			// Stall the RPC at a deterministic point instead of waiting for
			// a wall-clock two-minute observation window in every test.
			var reads, rounds int
			transport := rpcTransport(func(req *http.Request) (*http.Response, error) {
				body, e := io.ReadAll(req.Body)
				if e != nil {
					return nil, e
				}
				// Switch after sampling A and its bitmap, before the first receipt.
				if temporary && rounds == 1 && bytes.Contains(body, []byte("eth_getLogs")) {
					if reads == 0 {
						b.priorHead = types.CopyHeader(originalBlock)
						b.priorHead.Extra = []byte{1}
						b.head = types.CopyHeader(a.view.Head)
						b.head.ParentHash = b.priorHead.Hash()
						populate(b.priorHead, 500)
					} else if reads == 19 && branch != "fork until retry" {
						b.head, b.priorHead, b.logs = a.view.Head, originalBlock, originalLogs
					}
				}
				if bytes.Contains(body, []byte("eth_getTransactionByHash")) {
					reads++
					if reads%20 == 0 && (branch == "sparse" || reads == 20 && branch != "same round fork") {
						return nil, context.DeadlineExceeded
					}
				}
				req.Body = io.NopCloser(bytes.NewReader(body))
				w := httptest.NewRecorder()
				f.server.ServeHTTP(w, req)
				return w.Result(), nil
			})
			client, err := rpc.DialOptions(t.Context(), "http://publisher.test", rpc.WithHTTPClient(&http.Client{Transport: transport}))
			f.check(err)
			defer client.Close()
			a.client = ethclient.NewClient(client)
			a.readView = func(context.Context) (settlementView, error) {
				rounds++
				if rounds == 2 {
					if branch == "sparse" {
						return a.view, nil
					}
					saved := a.position(batch, want[18].GroupIndex)
					f.check(saved.load(a.manager))
					if saved.Included == nil || saved.Included.TxHash != want[18].TxHash {
						t.Fatal("lost confirmed prefix")
					}
					switch branch {
					case "fork until timeout", "fork until retry", "same round fork":
						b.priorHead = originalBlock
						b.head, b.logs, want = a.view.Head, originalLogs, originalCarriers
					case "replacement":
						b.head = types.CopyHeader(a.view.Head)
						b.head.Extra = []byte{1}
						a.view.Head = b.head
						populate(b.head, 500)
					}
				}
				return a.view, nil
			}
			var out bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			request := Task{All: true, BatchID: batch}
			if branch == "sparse" || branch == "cancel fork" {
				for i := range 3 {
					rounds++
					target, err := a.nextRequested(ctx, &request, 0, nil)
					if branch == "cancel fork" {
						if !errors.Is(err, context.DeadlineExceeded) {
							t.Fatal(err)
						}
						a.pending(&out, request)
						var pending publicationResult
						f.check(json.Unmarshal(out.Bytes(), &pending))
						if pending.Covered != 0 || len(pending.Carriers) != 0 {
							t.Fatal("unverified fork in timeout report", pending.Covered)
						}
						return
					}
					if i < 2 {
						if !errors.Is(err, context.DeadlineExceeded) {
							t.Fatal(err)
						}
					} else if err != nil || target == nil || target.GroupIndex != 0 || a.result.Covered != 250 || reads != 44 {
						t.Fatal("missing group starved", err, target, a.result.Covered, reads)
					}
				}
				return
			}
			f.check(a.poll(ctx, &out, &request, newMonitor(t, f.root)))
			var got publicationResult
			f.check(json.Unmarshal(out.Bytes(), &got))
			expectedReads := len(want) + 1
			if branch == "same round fork" {
				expectedReads = 86
				want = originalCarriers
			} else if branch != "stable" {
				expectedReads += 19
			}
			if !slices.Equal(got.Carriers, want) {
				t.Errorf("carrier report differs from canonical publications on %s", branch)
			}
			if got.State != "included" || got.Covered != 256 || reads != expectedReads || rounds != 2 || b.broadcasts != 0 {
				t.Fatalf("covered=%d carriers=%d reads=%d want=%d rounds=%d sends=%d", got.Covered, len(got.Carriers), reads, expectedReads, rounds, b.broadcasts)
			}
			if _, err := a.manager.Record(0); !errors.Is(err, pebble.ErrNotFound) {
				t.Fatal("unexpected local signing record", err)
			}
		})
	}
	t.Run("finalized partial coverage and missing registration", func(t *testing.T) {
		f := setup(t)
		a, ctx := f.a, t.Context()
		f.backend.mask.SetInt64(63)
		p := f.permit
		p.GasLimit = 50000
		p.MaxNetworkFeeWei = big.NewInt(3*50000 + 4*2*131072)
		f.write(a.permit, p)

		if err := a.process(ctx, task, 0, nil); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal(err)
		}
		r, err := a.manager.Record(0)
		check(err)
		tx, err := r.Versions[0].Request()
		check(err)
		if !isCompact(tx) || len(tx.BlobHashes()) != 3 || tx.Gas() != 50000 {
			t.Fatal("expected compact budget prefix")
		}
		proof, err := da.BlobGroupProof(hashes, 1)
		check(err)
		meta, err := m.MetadataCommitment()
		check(err)
		data, err := contract.Pack("publishDACompact", meta, uint64(9)<<32|1, proof)
		check(err)
		if !bytes.Equal(data, tx.Data()) {
			t.Fatal("wrong compact prefix")
		}
		check(a.manager.Close())
		f.open()
		a.Prepared = ""
		f.backend.mask.SetInt64(0)
		if err := a.process(ctx, task, 0, nil); !errors.Is(err, errRegistrationMissing) || a.reported.RegistrationMissingSince.IsZero() {
			t.Fatal("unreported registration loss", err)
		}
		since := a.reported.RegistrationMissingSince
		monitor := newMonitor(t, f.root)
		var after string
		blocked := a.round(ctx, &task, &after, monitor)
		check(a.publishStatus(monitor, blocked))
		status, err := jsonfile.Read[struct {
			CanSend, CanObserve bool
			LastError           string
			Task                publicationObservation
		}](filepath.Join(f.root, "worker.json"))
		check(err)
		o := status.Task
		if status.LastError != "waiting_for_registration" || status.CanSend || !status.CanObserve ||
			o.BatchID != id || o.Target != p.Target || o.Nonce == nil || *o.Nonce != 0 || !o.RegistrationMissingSince.Equal(since) {
			t.Fatal("lost blocked nonce or registration wait time", status.LastError, blocked)
		}
		pending, err := a.manager.Record(0)
		check(err)
		if len(pending.Versions) != 1 || !bytes.Equal(pending.Versions[0].Raw, r.Versions[0].Raw) || f.backend.broadcasts != 0 {
			t.Fatal("changed blocked nonce")
		}
		f.backend.mask.SetInt64(63)
		if err := a.process(ctx, task, 0, nil); !errors.Is(err, txmanager.ErrArchive) || !a.reported.RegistrationMissingSince.IsZero() {
			t.Fatal("failed to resume", err)
		}
		// Recovered registration permits a fee bump, never a method change.
		p.MaxNetworkFeeWei = p.CumulativeBudgetWei
		f.write(a.permit, p)
		a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
			return txmanager.View{Block: a.view.Head}, nil
		}
		op := txmanager.Operation{Action: txmanager.Replace, ExpectedHash: r.Versions[0].Hash, ID: "replace-compact", Apply: true}
		check(a.manager.Apply(op, p.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) }))
		var replacement types.Transaction
		check(replacement.UnmarshalBinary(f.backend.raw))
		if replacement.Nonce() != tx.Nonce() || replacement.Gas() != tx.Gas() || replacement.BlobGasFeeCap().Cmp(tx.BlobGasFeeCap()) <= 0 || !bytes.Equal(replacement.Data(), tx.Data()) || !slices.Equal(replacement.BlobHashes(), tx.BlobHashes()) || !slices.Equal(replacement.BlobTxSidecar().Proofs, tx.BlobTxSidecar().Proofs) {
			t.Fatal("compact replacement changed frozen range or failed to raise fees")
		}

	})
	t.Run("finalized bitmap timeout", func(t *testing.T) {
		f := setup(t)
		b := f.backend
		b.mask.SetInt64(63)
		b.unfinalized, b.stallFinal = true, t.Context().Done()
		f.a.readView = func(context.Context) (settlementView, error) {
			if b.finalReads.Load() > 0 && b.head == nil {
				b.advance()
			}
			next := f.a.view
			next.Head = b.GetBlockByNumber("latest", false)
			return next, nil
		}
		f.a.manager.Policy.RPCTimeout = 500 * time.Millisecond
		f.write(f.a.permit, f.permit)
		var after string
		single := Task{BatchID: id, GroupIndex: 1}
		if e := f.a.round(t.Context(), &single, &after, newMonitor(t, f.root)); !errors.Is(e, txmanager.ErrArchive) {
			t.Fatal("missing full fallback", e)
		}
		r, e := f.a.manager.Record(0)
		check(e)
		tx, e := r.Versions[0].Request()
		check(e)
		if b.head == nil || isCompact(tx) || len(r.Versions[0].Raw) == 0 || tx.GasFeeCap().Uint64() != 5 {
			t.Fatal("expected full signature priced at the new head")
		}
	})
	t.Run("unfinalized peer", func(t *testing.T) {
		f := setup(t)
		f.backend.mask.SetInt64(63)
		f.backend.unfinalized = true
		f.write(f.a.permit, f.permit)

		if err := f.a.process(t.Context(), task, 0, nil); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal(err)
		}
		r, err := f.a.manager.Record(0)
		check(err)
		tx, err := r.Versions[0].Request()
		check(err)
		if isCompact(tx) {
			t.Fatal("relied on peer registration")
		}
	})
	t.Run("timeout", func(t *testing.T) {
		f := setup(t)
		a, ctx, permit, write := f.a, t.Context(), f.permit, f.write
		check := f.check

		write(a.permit, permit)
		ctx, cancel := context.WithDeadline(ctx, time.Now())
		defer cancel()
		a.readView = func(ctx context.Context) (settlementView, error) { return settlementView{}, ctx.Err() }
		monitor := newMonitor(t, f.root)
		for _, q := range []Task{task, {BatchID: id, All: true}} {
			var out bytes.Buffer
			if e := a.poll(ctx, &out, &q, monitor); !errors.Is(e, context.DeadlineExceeded) {
				t.Fatal(e)
			}
			var got publicationResult
			check(json.Unmarshal(out.Bytes(), &got))
			if got.BatchID != id || got.BlobRange != nil || (got.GroupIndex == nil) != q.All || (!q.All && !slices.Equal(got.MissingGroups, []uint32{1})) || got.State != "pending" || got.AccountPending {
				t.Fatal("lost request identity before first head", got)
			}
		}
	})
	t.Run("invalid", func(t *testing.T) {
		f := setup(t)
		a, ctx, permit, write := f.a, t.Context(), f.permit, f.write

		*permit.LastGroup = 20
		write(a.permit, permit)
		config := filepath.Join(f.root, "account.json")
		write(config, a.Configuration)
		outOfBounds := Task{BatchID: id, GroupIndex: 2}
		f.check(Enqueue(io.Discard, config, outOfBounds))
		if err := a.ingest(ctx); !errors.Is(err, errInvalidRange) || a.intake.State != "rejected" {
			t.Fatal("out-of-Batch task was not rejected", err)
		}
		_, err := os.Stat(filepath.Join(a.TaskDirectory, outOfBounds.filename()+".rejected"))
		f.check(err)
		monitor := newMonitor(t, f.root)
		var after string
		for _, q := range []Task{{BatchID: id, GroupIndex: 7}, {BatchID: id, GroupIndex: 8}, {BatchID: id, GroupIndex: 8}} {
			if e := a.round(ctx, &q, &after, monitor); !errors.Is(e, errInvalidRange) {
				t.Fatal("invalid Prepared range", e)
			}
			if k, e := a.manager.NextTask(""); e != nil || k != "" {
				t.Fatal("partial admission", k, e)
			}
		}
	})
	peerCoverage := func(backend *rangeRPC, view settlementView, offset, count uint32) {
		head := view.Head
		h := hashes[offset : offset+count]
		peer := types.NewTx(&types.BlobTx{ChainID: uint256.NewInt(777), Nonce: uint64(offset), To: view.Address, BlobHashes: h})
		backend.peers[peer.Hash()] = peer
		data, e := event.Inputs.NonIndexed().Pack(offset / 6)
		if e != nil {
			t.Fatal(e)
		}
		entry := types.Log{Address: view.Address, Topics: []common.Hash{event.ID, id}, Data: data, TxHash: peer.Hash(), BlockHash: head.Hash(), BlockNumber: 10}
		backend.logs = append(backend.logs, entry)
		backend.receipts[peer.Hash()] = &types.Receipt{Status: 1, TxHash: peer.Hash(), BlockHash: head.Hash(), BlockNumber: head.Number, Logs: []*types.Log{&entry}}
		for i := offset; i < offset+count; i++ {
			backend.mask.SetBit(&backend.mask, int(i), 1)
		}
	}
	t.Run("secondary carrier unavailable", func(t *testing.T) {
		f := setup(t)
		a, b, ctx := f.a, f.backend, t.Context()
		f.write(a.permit, f.permit)
		f.check(os.MkdirAll(a.TaskDirectory, 0700))
		if err := a.process(ctx, Task{BatchID: id}, 0, nil); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal(err)
		}
		// The other group's bitmap is set, but its carrier is not yet
		// available from the RPC.
		other := a.position(id, 1)
		other.bindIndex(m, hashes, time.Now())
		f.check(other.saveTracked(a.manager, true))
		for i := 6; i < len(hashes); i++ {
			b.mask.SetBit(&b.mask, i, 1)
		}
		monitor := newMonitor(t, f.root)
		var after string
		stale := f.permit
		stale.Indexed = true
		f.write(a.permit, stale)
		a.watchAfter = a.position(id, 0).key()
		err := a.round(ctx, nil, &after, monitor)
		if !errors.Is(err, errPermission) || !errors.Is(err, errCarrierUnavailable) || a.statusReason(err) != "permission" {
			t.Fatal("lost a simultaneous primary or observation failure", err)
		}
		// A peer now covers the signed but unsent group. Both the resident
		// worker and --all must keep reporting its unresolved liability.
		f.write(a.permit, f.permit)
		peerCoverage(b, a.view, 0, 6)
		a.watchAfter = a.position(id, 0).key()
		for _, request := range []*Task{nil, {BatchID: id, All: true}} {
			err := a.round(ctx, request, &after, monitor)
			if !errors.Is(err, errCarrierUnavailable) {
				t.Fatal("lost secondary carrier error", err)
			}
			f.check(a.publishStatus(monitor, err))
			status, err := jsonfile.Read[struct {
				CanSend   bool
				LastError string
				Task      publicationObservation
			}](filepath.Join(f.root, "worker.json"))
			f.check(err)
			if status.CanSend || status.LastError != "operator_recovery_required" || b.broadcasts != 0 {
				t.Fatalf("secondary error displaced the blocked primary for %+v: %s, sends=%d", request, status.LastError, b.broadcasts)
			}
			if request == nil {
				if status.Task.GroupIndex != 0 || status.Task.Included == nil || status.Task.Included.TxHash != b.logs[0].TxHash {
					t.Fatal("rotating watch displaced the nonce owner")
				}
			} else if len(a.result.Carriers) != 0 || a.result.Covered != 0 {
				t.Fatal("reported partial coverage for an incomplete all-groups check")
			}
			out := httptest.NewRecorder()
			monitor.ServeHTTP(out, httptest.NewRequestWithContext(ctx, "GET", "/metrics", nil))
			if !strings.Contains(out.Body.String(), `metis_worker_blocked{service="publisher",reason="operator_recovery_required"} 1`) {
				t.Fatal("missing recovery metric")
			}
		}
		f.check(a.manager.Close())
		f.open()
		next, err := a.manager.NextTask(a.position(id, 0).key())
		f.check(err)
		f.check(other.load(a.manager))
		if next != other.key() || !other.LastCheckedAt.IsZero() || other.Included != nil || other.Nonce != nil {
			t.Fatal("unverified carrier must stay pending without a completed observation or nonce", next)
		}
		peerCoverage(b, a.view, 6, 3)
		a.watchAfter = a.position(id, 0).key()
		f.check(a.round(ctx, nil, &after, monitor))
		f.check(other.load(a.manager))
		if other.Included == nil || other.Included.TxHash != b.logs[1].TxHash || other.Nonce != nil || b.broadcasts != 0 {
			t.Fatal("secondary coverage failed to recover after restart")
		}
	})
	coverGroup := func(f fixture, index uint32) {
		offset := index * da.BlobsPerGroup
		peerCoverage(f.backend, f.a.view, offset, min(da.BlobsPerGroup, uint32(len(hashes))-offset))
	}
	for _, group := range []uint32{0, 1} {
		t.Run(fmt.Sprintf("partial coverage with occupied nonce %d", group), func(t *testing.T) {
			f := setup(t)
			a, b, ctx := f.a, f.backend, t.Context()
			b.unfinalized = true
			f.write(a.permit, f.permit)
			if err := a.process(ctx, Task{BatchID: id, GroupIndex: group}, 0, nil); !errors.Is(err, txmanager.ErrArchive) {
				t.Fatal(err)
			}
			record, err := a.manager.Record(0)
			f.check(err)
			var signed types.Transaction
			f.check(signed.UnmarshalBinary(record.Versions[0].Raw))
			monitor := newMonitor(t, f.root)
			var after string
			other := Task{BatchID: id, GroupIndex: 1 - group}
			coverGroup(f, other.GroupIndex)
			peer := b.logs[0].TxHash
			f.check(a.round(ctx, &other, &after, monitor))

			// A replacement branch removes the other group's receipt.
			// Its next request is blocked before it can enter process.
			b.head = types.CopyHeader(a.view.Head)
			b.head.Extra = []byte("replacement")
			b.mask.SetInt64(0)
			b.logs = nil
			clear(b.receipts)
			type report struct {
				Task        publicationObservation
				CanSend     bool
				LastError   string
				ReservedWei string
			}
			blocked := func(request Task) report {
				t.Helper()
				err := a.round(ctx, &request, &after, monitor)
				if !errors.Is(err, txmanager.ErrBusy) || !slices.Equal(a.result.MissingGroups, []uint32{other.GroupIndex}) {
					t.Fatalf("expected missing group %d: %+v, %v", other.GroupIndex, a.result, err)
				}
				f.check(a.publishStatus(monitor, err))
				status, err := jsonfile.Read[report](filepath.Join(f.root, "worker.json"))
				f.check(err)
				if status.CanSend || status.ReservedWei != signed.Cost().String() || b.broadcasts != 0 {
					t.Fatalf("blocked publication changed liability: %+v, sends=%d", status, b.broadcasts)
				}
				return status
			}
			reported := blocked(other).Task
			saved := a.position(id, other.GroupIndex)
			f.check(saved.load(a.manager))
			for _, o := range []*publicationObservation{&reported, saved} {
				if o.GroupIndex != other.GroupIndex || o.Included != nil || len(o.PastInclusions) != 1 || o.PastInclusions[0].TxHash != peer {
					t.Fatalf("orphaned peer receipt: %+v", o)
				}
			}
			// Only the signed, unsent group is now covered by a peer.
			coverGroup(f, group)
			if status := blocked(Task{BatchID: id, All: true}); status.LastError != "operator_recovery_required" {
				t.Fatalf("hidden nonce recovery: %+v", status)
			}
		})
		t.Run(fmt.Sprintf("peer coverage lost before secondary confirmation %d", group), func(t *testing.T) {
			f := setup(t)
			a, b, ctx := f.a, f.backend, t.Context()
			f.write(a.permit, f.permit)
			f.check(os.MkdirAll(a.TaskDirectory, 0700))
			b.unfinalized = true
			if err := a.process(ctx, Task{BatchID: id, GroupIndex: group}, 0, nil); !errors.Is(err, txmanager.ErrArchive) {
				t.Fatal(err)
			}
			before, err := a.manager.Record(0)
			f.check(err)
			other := a.position(id, 1-group)
			other.bindIndex(m, hashes, time.Now())
			f.check(other.saveTracked(a.manager, true))
			monitor := newMonitor(t, f.root)
			var after string
			coverGroup(f, group)
			peer := b.logs[0].TxHash
			remaining, err := da.GroupMask(len(hashes), int(other.GroupIndex))
			f.check(err)
			b.mask.Or(&b.mask, remaining)
			a.watchAfter = a.position(id, group).key()
			err = a.round(ctx, nil, &after, monitor)
			if !errors.Is(err, errCarrierUnavailable) || a.statusReason(err) != "operator_recovery_required" {
				t.Fatal("expected peer coverage of an unsent nonce", err)
			}
			f.check(a.manager.Close())
			f.open()
			// A partial bitmap cannot revoke the old observation.
			b.head = types.CopyHeader(a.view.Head)
			b.head.Extra = []byte("replacement")
			b.mask.SetInt64(1)
			b.logs = nil
			clear(b.receipts)
			all := &Task{BatchID: id, All: true}
			if err = a.round(ctx, all, &after, monitor); err == nil || !strings.Contains(err.Error(), "partial Blob group") {
				t.Fatal("expected an invalid bitmap", err)
			}
			owner := a.position(id, group)
			f.check(owner.load(a.manager))
			if owner.Included == nil || owner.Included.TxHash != peer || len(owner.PastInclusions) != 0 {
				t.Fatal("revoked peer coverage without a valid observation")
			}
			// Only the unconfirmed other group is covered on the new branch.
			b.mask.Set(remaining)
			err = a.round(ctx, all, &after, monitor)
			if !errors.Is(err, errCarrierUnavailable) {
				t.Fatal(err)
			}
			f.check(a.publishStatus(monitor, err))
			status, err := jsonfile.Read[struct {
				CanSend     bool
				LastError   string
				ReservedWei string
			}](filepath.Join(f.root, "worker.json"))
			f.check(err)
			var signed types.Transaction
			f.check(signed.UnmarshalBinary(before.Versions[0].Raw))
			if status.CanSend || status.LastError != "unavailable" || status.ReservedWei != signed.Cost().String() || b.broadcasts != 0 {
				t.Fatalf("stale peer coverage after reorg: %+v, sends=%d", status, b.broadcasts)
			}
			f.check(owner.load(a.manager))
			if owner.Included != nil || len(owner.PastInclusions) != 1 || owner.PastInclusions[0].TxHash != peer {
				t.Fatal("lost the reorged inclusion history")
			}
			pending, err := a.manager.NextPending()
			f.check(err)
			if pending == nil || pending.ID != before.ID || pending.AutoReplacements != before.AutoReplacements ||
				len(pending.Versions) != 1 || !bytes.Equal(pending.Versions[0].Raw, before.Versions[0].Raw) || pending.HasBroadcastAttempt() {
				t.Fatal("changed the pending signed publication")
			}
			// Once the other carrier and archive return, send the original bytes.
			coverGroup(f, other.GroupIndex)
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
				return txmanager.View{Block: b.head}, nil
			}
			f.check(a.round(ctx, all, &after, monitor))
			if b.broadcasts != 1 || !bytes.Equal(b.raw, before.Versions[0].Raw) {
				t.Fatal("did not recover the original signed publication")
			}
		})
		t.Run(fmt.Sprintf("all groups pending %d", group), func(t *testing.T) {
			f := setup(t)
			a, b, ctx := f.a, f.backend, t.Context()
			f.write(a.permit, f.permit)
			if err := a.process(ctx, Task{BatchID: id, GroupIndex: group}, 0, nil); !errors.Is(err, txmanager.ErrArchive) {
				t.Fatal(err)
			}
			prior, err := a.manager.Record(0)
			f.check(err)
			var signed types.Transaction
			f.check(signed.UnmarshalBinary(prior.Versions[0].Raw))
			monitor := newMonitor(t, f.root)
			// The other group is before or after the blocked group in key
			// order. Its first coverage must survive a primary error.
			other := a.position(id, 1-group)
			other.bindIndex(m, hashes, time.Now())
			f.check(other.saveTracked(a.manager, true))
			coverGroup(f, other.GroupIndex)
			f.check(os.MkdirAll(a.TaskDirectory, 0700))
			stale := f.permit
			stale.Indexed = true
			f.write(a.permit, stale)
			a.watchAfter = a.position(id, group).key()
			var after string
			if err := a.round(ctx, nil, &after, monitor); !errors.Is(err, errPermission) || a.reported == nil || a.reported.GroupIndex != group {
				t.Fatal("rotation displaced the blocked primary", a.reported, err)
			}
			f.check(other.load(a.manager))
			if other.Included == nil || other.Included.TxHash != b.logs[0].TxHash || other.Nonce != nil || b.broadcasts != 0 {
				t.Fatal("other group lost coverage or acquired a nonce", other.Included, other.Nonce)
			}
			f.write(a.permit, f.permit)
			coverGroup(f, group)
			all := Task{BatchID: id, All: true}
			for attempt := range 2 {
				if attempt == 1 {
					f.check(a.manager.Close())
					f.open()
				}
				var after string
				f.check(a.round(ctx, &all, &after, monitor))
				f.check(a.publishStatus(monitor, nil))
				status, err := jsonfile.Read[struct {
					CanSend     bool
					LastError   string
					ReservedWei string
				}](filepath.Join(f.root, "worker.json"))
				f.check(err)
				var result bytes.Buffer
				f.check(a.publishResult(&result, &all, nil))
				var got publicationResult
				f.check(json.Unmarshal(result.Bytes(), &got))
				r, err := a.manager.Record(0)
				f.check(err)
				if status.CanSend || status.LastError != "operator_recovery_required" || !got.AccountPending || len(got.Carriers) != 2 || got.Covered != 9 || b.broadcasts != 0 || len(r.Versions) != 1 || r.Versions[0].SigningAttempts != 1 || !bytes.Equal(prior.Versions[0].Raw, r.Versions[0].Raw) || status.ReservedWei != signed.Cost().String() {
					t.Fatalf("attempt %d: %+v result %+v broadcasts %d", attempt, status, got, b.broadcasts)
				}
			}
		})
	}
	t.Run("Indexed-tail-reorg", func(t *testing.T) {
		f := setup(t)
		a, b := f.a, f.backend
		a.Indexed, f.permit.Indexed, b.unfinalized = true, true, true
		f.check(a.manager.ConfigurePublication(true))
		*f.permit.FirstGroup = 1
		f.write(a.permit, f.permit)
		live := preparedapi.NewLive(&batchStore{p: prepared, blobs: blobs[:]})
		start := preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
		f.check(live.Extend(start, []preparedapi.Ref{preparedapi.Reference(prepared)}, time.Now().Add(time.Minute)))
		a.source = live
		peerCoverage(b, a.view, 0, 6)
		monitor := newMonitor(t, f.root)
		var after string
		round := func() error { return a.round(t.Context(), nil, &after, monitor) }
		if err := round(); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("expected a signed tail awaiting archival", err)
		}
		original, err := a.manager.Record(0)
		f.check(err)
		tx, err := original.Versions[0].Request()
		f.check(err)
		if original.Intent.Publication.Offset != 6 || isCompact(tx) || b.broadcasts != 0 {
			t.Fatal("expected a full tail publication")
		}

		// Only the peer's carrier disappeared. Recovery still needs authority
		// for the frozen tail, even though group zero now also needs publishing.
		b.head = types.CopyHeader(a.view.Head)
		b.head.Extra = []byte("peer removed")
		b.mask.SetInt64(0)
		b.logs = nil
		clear(b.receipts)
		a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
			return txmanager.View{Block: b.head}, nil
		}
		*f.permit.FirstGroup, *f.permit.LastGroup = 0, 0
		f.write(a.permit, f.permit)
		if e := round(); !errors.Is(e, errPermission) || b.broadcasts != 0 {
			t.Fatal("recovered without tail permission", e)
		}
		*f.permit.FirstGroup, *f.permit.LastGroup = 1, 1
		f.write(a.permit, f.permit)
		f.check(round())
		recovered, err := a.manager.Record(0)
		f.check(err)
		if b.broadcasts != 1 || !bytes.Equal(b.raw, original.Versions[0].Raw) ||
			len(recovered.Versions) != 1 || recovered.Versions[0].SigningAttempts != 1 {
			t.Fatal("did not replay the original signed tail")
		}
		if _, err = a.manager.Record(1); !errors.Is(err, pebble.ErrNotFound) {
			t.Fatal("allocated another nonce", err)
		}
	})
	t.Run("Indexed-explicit-queue-roundtrip", func(t *testing.T) {
		f := setup(t)
		a, b, ctx := f.a, f.backend, t.Context()
		b.unfinalized = true
		f.check(a.manager.ConfigurePublication(false))
		f.write(a.permit, f.permit)
		config := filepath.Join(f.root, "config")
		f.write(config, a.Configuration)
		for _, g := range []uint32{0, 1} {
			f.check(Enqueue(io.Discard, config, Task{BatchID: id, GroupIndex: g}))
		}
		monitor := newMonitor(t, f.root)
		var after string
		round := func() error { return a.round(ctx, nil, &after, monitor) }
		a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
			return txmanager.View{Block: a.view.Head}, nil
		}
		f.check(round())
		first, e := a.manager.Record(0)
		f.check(e)
		if first.Intent.Publication.Offset != 0 || b.broadcasts != 1 {
			t.Fatal("expected explicit group 0")
		}
		q, e := os.ReadDir(a.TaskDirectory)
		f.check(e)
		if len(q) != 0 {
			t.Fatal("queue not consumed")
		}
		live := preparedapi.NewLive(&batchStore{p: prepared, blobs: blobs[:]})
		f.check(live.Extend(preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor), []preparedapi.Ref{preparedapi.Reference(prepared)}, time.Now().Add(time.Minute)))
		switchMode := func(indexed bool) {
			f.check(a.manager.Close())
			f.open()
			f.check(a.manager.ConfigurePublication(indexed))
			a.Indexed = indexed
			f.permit.Indexed = indexed
			f.write(a.permit, f.permit)
			after = ""
			a.watchAfter = ""
			a.resetProgress()
			if indexed {
				a.source = live
			} else {
				a.source = nil
			}
		}
		switchMode(true)
		e = round()
		if !errors.Is(e, errSource) {
			t.Fatal(e)
		}
		switchMode(false)
		b.nonce = 1
		b.mask.SetInt64(63)
		h := first.Versions[0].Hash
		data, e := event.Inputs.NonIndexed().Pack(uint32(0))
		f.check(e)
		b.receipts[h] = &types.Receipt{TxHash: h, BlockNumber: a.view.Head.Number, BlockHash: a.view.Head.Hash(), Status: 1, GasUsed: 50000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: 6 * 131072, BlobGasPrice: big.NewInt(1), Logs: []*types.Log{{Address: a.view.Address, Topics: []common.Hash{event.ID, id}, Data: data, TxHash: h, BlockHash: a.view.Head.Hash(), BlockNumber: 10}}}
		for range 6 {
			e = round()
			if e != nil && !errors.Is(e, txmanager.ErrArchive) {
				t.Fatal(e)
			}
		}
		tail, e := a.manager.Record(1)
		f.check(e)
		if tail.Intent.Publication.Offset != 6 || tail.PublicationSource != txmanager.Explicit || len(tail.Versions) != 1 || b.broadcasts != 1 {
			t.Fatal("lost queued tail or signed in the wrong mode", b.broadcasts)
		}
	})
	t.Run("Indexed-expired-finality", func(t *testing.T) {
		f := setup(t)
		a, b := f.a, f.backend
		a.Indexed = true
		f.check(a.manager.ConfigurePublication(true))
		f.permit.Indexed = true
		f.write(a.permit, f.permit)
		a.live = preparedapi.NewLive(&batchStore{p: prepared, blobs: blobs[:]})
		a.source = a.live
		start := preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
		f.check(a.live.Extend(start, []preparedapi.Ref{preparedapi.Reference(prepared)}, time.Now().Add(time.Minute)))
		_, e := a.discover(t.Context(), false)
		f.check(e)
		peerCoverage(b, a.view, 0, 6)
		f.permit.Expires = time.Now().Add(-time.Minute)
		f.write(a.permit, f.permit)
		var after string
		monitor := newMonitor(t, f.root)
		key := a.position(id, 0).key()
		for range 2 {
			if e = a.round(t.Context(), nil, &after, monitor); !errors.Is(e, errPermission) {
				t.Fatal(e)
			}
		}
		active, e := a.manager.Tracked(key)
		f.check(e)
		tail, e := a.manager.Tracked(a.position(id, 1).key())
		f.check(e)
		if active || !tail || b.broadcasts != 0 {
			t.Fatal("expected only the missing group to remain active", active, tail, b.broadcasts)
		}
	})
	maxBatchHeadAdvance := func(t *testing.T, indexed bool) {
		f := setup(t)
		a, b := f.a, f.backend
		a.Indexed = indexed
		f.check(a.manager.ConfigurePublication(indexed))
		f.permit.Indexed = indexed
		*f.permit.LastGroup = 42
		f.write(a.permit, f.permit)
		data := make([]kzg4844.Blob, 256)
		list := make([]common.Hash, 256)
		for i := range data {
			data[i] = blobs[i%6]
			list[i] = hashes[i%6]
		}
		manifest := m
		manifest.EncodedLength = 256 * da.BlobCapacity
		manifest.BlobHashesRoot = da.BlobHashRoot(list)
		batch, e := manifest.ID()
		f.check(e)
		p := da.Prepared{ID: batch, Manifest: manifest, BlobVersionedHashes: list}
		live := preparedapi.NewLive(&batchStore{p: p, blobs: data})
		a.source = live
		f.check(live.Extend(preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor), []preparedapi.Ref{preparedapi.Reference(p)}, time.Now().Add(time.Minute)))
		base := a.view.Head
		peer := types.NewTx(&types.BlobTx{ChainID: uint256.NewInt(777), To: a.view.Address, BlobHashes: list[:6]})
		b.peers[peer.Hash()] = peer
		r := &types.Receipt{Status: 1, TxHash: peer.Hash(), BlockHash: base.Hash(), BlockNumber: base.Number}
		b.receipts[peer.Hash()] = r
		for i := range 42 {
			raw, e := event.Inputs.NonIndexed().Pack(uint32(i))
			f.check(e)
			entry := types.Log{Index: uint(i), Address: a.view.Address, Topics: []common.Hash{event.ID, batch}, Data: raw, TxHash: peer.Hash(), BlockHash: base.Hash(), BlockNumber: 10}
			b.logs = append(b.logs, entry)
			r.Logs = append(r.Logs, &entry)
		}
		b.mask.Sub(new(big.Int).Lsh(big.NewInt(1), 252), big.NewInt(1))
		// The first 42 groups share a verified carrier. Advance the canonical
		// head once per full scan before the signing boundary.
		a.readView = func(context.Context) (settlementView, error) {
			if b.peerReads.Load() >= 42 {
				b.peerReads.Store(0)
				b.advance()
			}
			next := a.view
			next.Head = b.GetBlockByNumber("latest", false)
			return next, nil
		}
		var after string
		monitor := newMonitor(t, f.root)
		var request *Task
		if !indexed {
			request = &Task{BatchID: batch, All: true}
		}
		e = a.round(t.Context(), request, &after, monitor)
		if !errors.Is(e, txmanager.ErrArchive) || b.head == nil {
			t.Fatal("tail stalled on a canonical extension", e)
		}
		winner, e := a.manager.Record(0)
		f.check(e)
		tx, e := winner.Versions[0].Request()
		f.check(e)
		if winner.Intent.Publication.Offset != 252 || !slices.Equal(winner.Intent.Publication.VersionedHashes, list[252:]) ||
			winner.Versions[0].SigningAttempts != 1 || b.broadcasts != 0 || tx.GasFeeCap().Uint64() != 5 {
			t.Fatal("wrong tail reservation")
		}
	}
	t.Run("Indexed-max-batch-head-advance", func(t *testing.T) { maxBatchHeadAdvance(t, true) })
	t.Run("All-max-batch-head-advance", func(t *testing.T) { maxBatchHeadAdvance(t, false) })
	for _, change := range []string{"reorg", "coverage", "nonce"} {
		t.Run("All-refresh-"+change, func(t *testing.T) {
			f := setup(t)
			a, b := f.a, f.backend
			b.unfinalized = true
			f.write(a.permit, f.permit)
			peerCoverage(b, a.view, 0, 6)
			want := errViewChanged
			a.readView = func(context.Context) (settlementView, error) {
				if b.peerReads.Load() != 0 && b.head == nil {
					b.advance()
					switch change {
					case "reorg":
						b.priorHead = types.CopyHeader(b.priorHead)
						b.priorHead.Extra = []byte("replaced carrier")
						b.head.ParentHash = b.priorHead.Hash()
					case "coverage":
						b.mask.SetInt64(511)
					case "nonce":
						b.nonce = 1
						want = txmanager.ErrUnknownNonce
					}
				}
				next := a.view
				next.Head = b.GetBlockByNumber("latest", false)
				return next, nil
			}
			var after string
			err := a.round(t.Context(), &Task{BatchID: id, All: true}, &after, newMonitor(t, f.root))
			if b.head == nil || !errors.Is(err, want) {
				t.Fatalf("expected %v after %s, got %v", want, change, err)
			}
			if _, e := a.manager.Record(0); !errors.Is(e, pebble.ErrNotFound) || b.broadcasts != 0 {
				t.Fatal("spent against stale coverage or nonce", e)
			}
		})
	}
	t.Run("legacy signed publication", func(t *testing.T) {
		f := setup(t)
		a := f.a
		f.write(a.permit, f.permit)
		if e := a.process(t.Context(), Task{BatchID: id}, 0, nil); !errors.Is(e, txmanager.ErrArchive) {
			t.Fatal(e)
		}
		r, e := a.manager.Record(0)
		f.check(e)
		f.check(a.manager.Close())
		// Reproduce the pre-Indexed journal with a real signed six-Blob sidecar.
		r.PublicationSource = ""
		raw, e := json.Marshal(r)
		f.check(e)
		db, e := pebble.Open(a.Domain.Directory(f.root), nil)
		f.check(e)
		f.check(db.Set(append([]byte("nonce/"), make([]byte, 8)...), raw, pebble.Sync))
		f.check(db.Close())
		op := txmanager.Operation{Action: txmanager.Replay, ExpectedHash: r.Versions[0].Hash}
		for _, upgraded := range []bool{false, true} {
			if upgraded {
				f.open()
				f.check(a.manager.ConfigurePublication(true))
				f.check(a.manager.Close())
			}
			a.manager, e = txmanager.ReadOnly(f.root, a.Domain)
			f.check(e)
			a.manager.Policy = txmanager.Defaults(true)
			got, e := a.manager.Target(op)
			f.check(e)
			if got.PublicationSource != txmanager.Explicit || got.ID != r.ID || !bytes.Equal(got.Versions[0].Raw, r.Versions[0].Raw) ||
				got.Versions[0].Reservation.OperatingTotalWei.Cmp(r.Versions[0].Reservation.OperatingTotalWei) != 0 {
				t.Fatalf("lost source, signed bytes or reservation (upgraded=%v)", upgraded)
			}
			f.check(a.preview(t.Context(), io.Discard, op, got))
			f.check(a.manager.Close())
		}
		f.open()
	})
	for _, transport := range []string{"local", "http"} {
		t.Run("Indexed-source-"+transport, func(t *testing.T) {
			f := setup(t)
			a, b := f.a, f.backend
			a.Indexed = true
			f.check(a.manager.ConfigurePublication(true))
			store := &batchStore{p: prepared, blobs: blobs[:]}
			store.p.CollectionStartedAt = time.Unix(100, 0).UTC()
			store.p.FinalizationStartedAt = time.Unix(110, 0).UTC()
			store.p.PreparedAt = time.Unix(112, 0).UTC()
			live := preparedapi.NewLive(store)
			remote := onlineBuilder(t, live)
			if transport == "http" {
				a.Prepared = string(remote)
			} else {
				a.live = live
				a.source = live
			}
			c := preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
			ref := preparedapi.Reference(prepared)
			monitor := newMonitor(t, f.root)
			var after string
			sample := func(want error) {
				t.Helper()
				err := a.round(t.Context(), nil, &after, monitor)
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
				if b.broadcasts != 0 {
					t.Fatal("unexpected send")
				}
				if !errors.Is(want, txmanager.ErrArchive) {
					if _, e := a.manager.Record(0); !errors.Is(e, pebble.ErrNotFound) {
						t.Fatal("unexpected reservation", e)
					}
				}
			}
			extend := func(refs ...preparedapi.Ref) { f.check(live.Extend(c, refs, time.Now().Add(time.Minute))) }
			sample(preparedapi.ErrNotAvailable)
			extend()
			sample(nil)
			if !a.progress.Known || a.progress.Prepared != c.After || a.progress.OldestPending != nil {
				t.Fatal("empty chain")
			}
			c.Anchor.AcceptedID[0]++
			extend(ref)
			sample(preparedapi.ErrChanged)
			a.view.Anchor = c.Anchor
			a.permit = ""
			sample(errPermission)
			if !slices.Equal(a.progress.Missing, []uint32{0, 1}) {
				t.Fatal(a.progress.Missing)
			}
			wantTimes := batchTimes{store.p.CollectionStartedAt, store.p.FinalizationStartedAt, store.p.PreparedAt}
			if p := a.progress.OldestPending; a.progress.Batch != ref.ID || p == nil || *p != wantTimes {
				t.Fatal("missing timing for the first publication gap", p)
			}
			checkPendingStatus(t, f, monitor, errPermission, &wantTimes)
			f.permit.Indexed = true
			*f.permit.FirstGroup = 1
			path := filepath.Join(f.root, "permit")
			f.write(path, f.permit)
			sample(errPermission)
			a.permit = path
			sample(errOutsidePermission)
			peerCoverage(b, a.view, 0, 6)
			for _, fault := range []int32{1, 2} {
				store.fault.Store(fault)
				sample(preparedapi.ErrNotAvailable)
				if live.Health().State != "Unavailable" {
					t.Fatal("corrupt source kept selection")
				}
				store.fault.Store(0)
				extend(ref)
				sample(preparedapi.ErrChanged)
			}
			b.balance = 1
			sample(txmanager.ErrBalance)
			b.balance = 0
			low := f.permit
			low.FeeCapWei = big.NewInt(1)
			f.write(path, low)
			sample(txmanager.ErrFeeCap)
			f.write(path, f.permit)
			sample(txmanager.ErrArchive)
			r, e := a.manager.Record(0)
			f.check(e)
			if r.Intent.Publication.Offset != 6 || r.PublicationSource != txmanager.Indexed || len(r.Versions) != 1 || r.Versions[0].SigningAttempts != 1 {
				t.Fatal("wrong tail liability")
			}
		})
	}
	for _, mode := range []string{"startup", "missed", "wake"} {
		t.Run("Indexed-poll-"+mode, func(t *testing.T) {
			f := setup(t)
			a := f.a
			a.Indexed = true
			f.check(a.manager.ConfigurePublication(true))
			f.permit.Indexed = true
			f.write(a.permit, f.permit)
			var calls atomic.Int32
			trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(503) }))
			defer trap.Close()
			a.Prepared = trap.URL
			live := preparedapi.NewLive(&batchStore{p: prepared, blobs: blobs[:]})
			a.live = live
			a.source = live
			c := preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
			ref := preparedapi.Reference(prepared)
			f.check(live.Extend(c, nil, time.Now().Add(time.Minute)))
			c.Version, _ = live.Resume(c)
			<-live.Wake()
			if mode == "startup" {
				f.check(live.Extend(c, []preparedapi.Ref{ref}, time.Now().Add(time.Minute)))
				<-live.Wake()
				// Stop after Watch creation, then after the provisional nonce is persisted.
				a.permit = filepath.Join(f.root, "permit")
				planned, e := a.discover(t.Context(), false)
				f.check(e)
				if planned == nil || planned.GroupIndex != 0 {
					t.Fatal("no first watch")
				}
				for _, reserve := range []bool{false, true} {
					if reserve {
						o := a.position(id, 0)
						f.check(o.load(a.manager))
						o.ProvisionalNonce = new(uint64)
						f.check(o.saveTracked(a.manager, true))
					}
					f.check(a.manager.Close())
					f.open()
					f.check(a.manager.ConfigurePublication(true))
					a.resetProgress()
					if _, err := a.manager.Record(0); !errors.Is(err, pebble.ErrNotFound) {
						t.Fatal("watch owns nonce", err)
					}
				}
			}
			a.manager.Policy.PollInterval = time.Hour
			if mode == "missed" {
				a.manager.Policy.PollInterval = 50 * time.Millisecond
			} else {
				a.wake = live.Wake()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			monitor := newMonitor(t, f.root)
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
				cancel()
				return txmanager.View{}, txmanager.ErrArchive
			}
			done := make(chan error, 1)
			go func() { done <- a.poll(ctx, io.Discard, nil, monitor) }()
			if mode != "startup" {
				for ctx.Err() == nil {
					if _, e := os.Stat(filepath.Join(f.root, "worker.json")); e == nil {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				f.check(live.Extend(c, []preparedapi.Ref{ref}, time.Now().Add(time.Minute)))
			}
			f.check(<-done)
			r, err := a.manager.Record(0)
			f.check(err)
			if r.Intent.Publication.Offset != 0 || r.Versions[0].SigningAttempts != 1 || calls.Load() != 0 {
				t.Fatal("incorrect local wake", calls.Load())
			}
			if _, err = a.manager.Record(1); !errors.Is(err, pebble.ErrNotFound) {
				t.Fatal("duplicate nonce")
			}
		})
	}
	for _, scenario := range []string{"tail", "renew", "lost-broadcast", "revoke", "replace", "budget", "prefix", "archive-revoke", "archive-replace", "archive-budget", "archive-prefix", "archive-both", "switch", "lost", "manual", "manual-uncovered"} {
		t.Run("Indexed-"+scenario, func(t *testing.T) {
			f := setup(t)
			a, b, ctx := f.a, f.backend, t.Context()
			a.Indexed = true
			a.TaskDirectory = ""
			live := preparedapi.NewLive(nil)
			start := preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
			ref := preparedapi.Reference(prepared)
			f.check(live.Extend(start, []preparedapi.Ref{ref}, time.Now().Add(time.Minute)))
			a.live = live
			a.source = indexedFixture{Remote: preparedapi.Remote(api.URL), live: live}
			f.check(a.manager.Close())
			if scenario == "renew" || scenario == "lost-broadcast" || scenario == "tail" {
				b.unfinalized = true
			}
			backend := &openingHook{WorkingKey: signer}
			var err error
			a.manager, err = txmanager.Open(f.root, a.Domain, a.client, backend)
			f.check(err)
			f.check(a.manager.ConfigurePublication(true))
			permit := f.permit
			permit.Indexed = true
			monitor := newMonitor(t, f.root)
			var after string
			round := func() error { return a.round(ctx, nil, &after, monitor) }
			for _, kind := range []string{"missing", "wrong", "expired", "partial"} {
				p := permit
				want := errPermission
				switch kind {
				case "wrong":
					p.Indexed = false
				case "expired":
					p.Expires = time.Now().Add(-time.Second)
				case "partial":
					*p.FirstGroup = 1
					want = errOutsidePermission
				}
				if kind != "missing" {
					f.write(a.permit, p)
				}
				if e := round(); !errors.Is(e, want) {
					t.Fatal(kind, e)
				}
				if key, e := a.manager.NextTask(""); e != nil || key != "" || backend.opens != 0 {
					t.Fatal(kind, key, e)
				}
			}
			peerCoverage(b, a.view, 0, 6)
			prior := types.CopyHeader(a.view.Head)
			prior.Number = big.NewInt(9)
			a.progress.evidence = prior
			b.priorHead = types.CopyHeader(prior)
			change := func() {
				switch scenario {
				case "revoke", "archive-revoke":
					f.check(os.Remove(a.permit))
				case "replace", "archive-replace", "archive-both":
					live.Invalidate()
				case "budget", "archive-budget":
					reduced := permit
					reduced.CumulativeBudgetWei = big.NewInt(1)
					f.write(a.permit, reduced)
				}
				if scenario == "prefix" || scenario == "archive-prefix" || scenario == "archive-both" {
					b.priorHead.Extra = []byte("rollback")
				}
			}
			backend.hook = func() {
				if !strings.HasPrefix(scenario, "archive") {
					change()
				}
			}
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
				if strings.HasPrefix(scenario, "archive") {
					change()
				}
				if scenario == "switch" || scenario == "manual-uncovered" {
					return txmanager.View{}, txmanager.ErrArchive
				}
				return txmanager.View{Block: a.view.Head}, nil
			}
			if scenario == "lost-broadcast" {
				b.accept = false
			}
			backend.lose = scenario == "lost" || scenario == "manual"
			err = round()
			if (scenario == "prefix" || scenario == "archive-prefix" || scenario == "archive-both") && a.progress.Known {
				t.Fatal("stale progress")
			}
			record, e := a.manager.Record(0)
			if (scenario == "budget" || scenario == "archive-budget") && !errors.Is(err, txmanager.ErrBudget) {
				t.Fatal("expected a reduced budget to prevent spending", err)
			}
			switch scenario {
			case "revoke", "replace", "prefix", "budget":
				if err == nil || !errors.Is(e, pebble.ErrNotFound) || b.broadcasts != 0 || backend.opens != 1 || backend.calls != 0 {
					t.Fatal(err, e, b.broadcasts, backend.opens, backend.calls)
				}
				return
			case "lost-broadcast":
				if b.broadcasts != 1 {
					t.Fatal("missing send", err)
				}
			case "tail", "renew", "archive-prefix":
				if err != nil || b.broadcasts != 1 {
					t.Fatal(err, b.broadcasts)
				}
			default:
				if err == nil || b.broadcasts != 0 {
					t.Fatal(err, b.broadcasts)
				}
			}
			if e != nil || record.PublicationSource != txmanager.Indexed || record.Intent.Publication.Offset != 6 || record.Versions[0].SigningAttempts != 1 {
				t.Fatal(e, err)
			}
			if scenario == "archive-revoke" || scenario == "archive-replace" || scenario == "archive-budget" {
				state, err := a.manager.Snapshot(0, nil)
				f.check(err)
				v := record.Versions[0]
				var signed types.Transaction
				f.check(signed.UnmarshalBinary(v.Raw))
				if backend.calls != 1 || record.HasBroadcastAttempt() || state.Pending != 1 || record.Intent.Authorization != permit.Authorization ||
					v.Hash != signed.Hash() || signed.Nonce() != 0 || !slices.Equal(signed.BlobHashes(), hashes[6:]) || state.ReservedWei != signed.Cost().String() {
					t.Fatal("lost signed liability during archive", v.Hash, backend.calls, state)
				}
				t.Logf("Indexed nonce=0 version=%s signing=%d sends=%d reserved=%s wei", v.Hash, backend.calls, b.broadcasts, state.ReservedWei)
			}
			if scenario == "lost-broadcast" || scenario == "renew" {
				if b.broadcasts != 1 {
					t.Fatal("missing send attempt", err)
				}
				hash := record.Versions[0].Hash
				b.nonce = 1
				b.receipts[hash] = &types.Receipt{TxHash: hash, BlockNumber: a.view.Head.Number, BlockHash: a.view.Head.Hash(), GasUsed: 50000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: 3 * 131072, BlobGasPrice: big.NewInt(1), Logs: []*types.Log{}}
				restart := func() {
					f.check(a.manager.Close())
					f.open()
					f.check(a.manager.ConfigurePublication(true))
				}
				restart()
				if e = round(); e == nil {
					t.Fatal("failed transaction renewed without permission")
				}
				snapshot, e := a.manager.Snapshot(0, nil)
				f.check(e)
				if snapshot.NextNonce != 1 || snapshot.Pending != 0 || snapshot.Counters.CanonicalFeeWei.Int64() != 100000+3*131072 || b.broadcasts != 1 {
					t.Fatal("incorrect restart accounting", snapshot)
				}
				restart()
				if e = round(); e == nil {
					t.Fatal("renewed after restart")
				}
				if scenario == "lost-broadcast" {
					return
				}
				permit.Authorization = common.Hash{2}
				f.write(a.permit, permit)
				if e = round(); !errors.Is(e, txmanager.ErrArchive) {
					t.Fatal("renewal", e)
				}
				renewed, e := a.manager.Record(1)
				f.check(e)
				if renewed.PublicationSource != txmanager.Indexed || renewed.Intent.Authorization != permit.Authorization {
					t.Fatal("renewal source")
				}
				delete(b.receipts, hash)
				b.nonce = 0
				b.head = types.CopyHeader(a.view.Head)
				b.head.Extra = []byte("orphan failed receipt")
				for _, r := range b.receipts {
					r.BlockHash = b.head.Hash()
				}
				for j := range b.logs {
					b.logs[j].BlockHash = b.head.Hash()
				}
				restart()
				for range 2 {
					if e = round(); e == nil {
						t.Fatal("renewed authority used for original liability")
					}
					original, e := a.manager.Record(0)
					f.check(e)
					snapshot, e = a.manager.Snapshot(0, nil)
					f.check(e)
					if original.ID != record.ID || original.Intent.Authorization != record.Intent.Authorization || original.PublicationSource != txmanager.Indexed || original.Included != nil || snapshot.NextNonce != 0 || snapshot.Counters.CanonicalFeeWei.Sign() != 0 || snapshot.Counters.Reorg != 1 || b.broadcasts != 1 || a.reported.Nonce == nil || *a.reported.Nonce != 0 {
						t.Fatal("reorg lost original liability", snapshot)
					}
				}
				return
			}
			if scenario == "tail" {
				checkPendingStatus(t, f, monitor, nil, &batchTimes{prepared.CollectionStartedAt, prepared.FinalizationStartedAt, prepared.PreparedAt})
				// The Builder disappears after exposure but the canonical receipt
				// must settle the local reservation independently.
				live.Invalidate()
				b.nonce = 1
				b.mask.SetInt64(511)
				h := a.view.Head
				hash := record.Versions[0].Hash
				data, e := event.Inputs.NonIndexed().Pack(uint32(1))
				f.check(e)
				b.receipts[hash] = &types.Receipt{TxHash: hash, BlockNumber: h.Number, BlockHash: h.Hash(), Status: 1, GasUsed: 50000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: 3 * 131072, BlobGasPrice: big.NewInt(1), Logs: []*types.Log{{Address: a.view.Address, Topics: []common.Hash{event.ID, id}, Data: data, TxHash: hash, BlockHash: h.Hash(), BlockNumber: 10}}}
				if e = round(); !errors.Is(e, preparedapi.ErrNotAvailable) {
					t.Fatal(e)
				}
				snap, e := a.manager.Snapshot(0, nil)
				f.check(e)
				if snap.Pending != 0 || snap.NextNonce != 1 || snap.Counters.CanonicalFeeWei.Int64() != 100000+3*131072 || b.broadcasts != 1 || a.progress.Known {
					t.Fatal("lost receipt during outage", snap)
				}
				f.check(live.Extend(start, []preparedapi.Ref{ref}, time.Now().Add(time.Minute)))
				if e = round(); !errors.Is(e, preparedapi.ErrChanged) {
					t.Fatal("accepted stale cursor", e)
				}
				f.check(round())
				if a.progress.Published != ref.End || a.progress.OldestPending != nil || b.broadcasts != 1 {
					t.Fatal("duplicated covered group")
				}
				checkPendingStatus(t, f, monitor, nil, nil)
				f.check(a.manager.Close())
				f.open()
				f.check(a.manager.ConfigurePublication(true))
				a.resetProgress()
				f.check(round())
				if b.broadcasts != 1 || a.progress.Published != ref.End {
					t.Fatal("duplicate after included restart")
				}
				if live.Pending() != 0 {
					t.Fatal("covered batch still pending")
				}
				a.readView = func(context.Context) (settlementView, error) { return settlementView{}, context.DeadlineExceeded }
				if err := round(); !errors.Is(err, context.DeadlineExceeded) || live.Pending() != 1 {
					t.Fatal("stale coverage after L1 outage", err)
				}
				a.readView = nil
				f.check(round())
				if live.Pending() != 0 {
					t.Fatal("coverage not restored after L1 recovery")
				}
			}
			if scenario == "manual" {
				// The peer completed this Batch after the signer lost its response.
				peerCoverage(b, a.view, 6, 3)
				a.view.Anchor.H, a.view.Anchor.BlockID, a.view.Anchor.AcceptedID = 1, m.LastBlockID, common.Hash{32}
				f.check(live.Extend(preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor), nil, time.Now().Add(time.Minute)))
				permit.AllowDuplicateSpend = true
				f.write(a.permit, permit)
				if e = round(); !errors.Is(e, preparedapi.ErrChanged) || backend.calls != 1 || b.broadcasts != 0 {
					t.Fatal("automatic recovery after acceptance", e, backend.calls, b.broadcasts)
				}
				version, digest := record.InterruptedPublication()
				op := txmanager.Operation{Action: txmanager.ActionResumeSigning, Intent: record.ID, Version: version, ExpectedDigest: digest, AcknowledgeDuplicate: true}
				f.check(a.manager.Close())
				a.manager, e = txmanager.ReadOnly(f.root, a.Domain)
				f.check(e)
				a.manager.Policy = txmanager.Defaults(true)
				a.KeystoreFile, a.PasswordFile = signer.KeystoreFile, signer.PasswordFile
				a.source, a.live, a.Prepared = nil, nil, ""
				rec, e := a.manager.Target(op)
				f.check(e)
				var out bytes.Buffer
				f.check(a.preview(ctx, &out, op, rec))
				var preview struct {
					SelectionChecked *bool
					DuplicateSpend   bool
				}
				f.check(json.Unmarshal(out.Bytes(), &preview))
				if preview.SelectionChecked == nil || *preview.SelectionChecked || !preview.DuplicateSpend || b.broadcasts != 0 {
					t.Fatal("misleading selection or duplicate warning, or premature send", out.String())
				}
				f.check(a.manager.Close())
				f.open()
				f.check(a.manager.ConfigurePublication(true))
				// The archive gate must still run after restoring the exact signature.
				op.ID, op.Apply = "resume", true
				e = a.manager.Apply(op, permit.Authorization, io.Discard, func(w io.Writer) error { return a.applyTransaction(ctx, w, op) })
				if !errors.Is(e, txmanager.ErrArchive) || b.broadcasts != 0 {
					t.Fatal("expected archive gate", e, b.broadcasts)
				}
				recovered, e := a.manager.Record(0)
				f.check(e)
				if recovered.ID != record.ID || len(recovered.Versions) != 1 || recovered.Versions[0].Digest != digest ||
					len(recovered.Versions[0].Raw) == 0 || recovered.Versions[0].SigningAttempts != 2 {
					t.Fatal("changed signing request")
				}
			}
			if scenario == "manual-uncovered" {
				live.Invalidate()
				if e = round(); !errors.Is(e, preparedapi.ErrNotAvailable) || b.broadcasts != 0 {
					t.Fatal("automatic dispatch without selection", e, b.broadcasts)
				}
				a.source, a.live, a.Prepared = nil, nil, ""
				a.KeystoreFile, a.PasswordFile = signer.KeystoreFile, signer.PasswordFile
				a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
					return txmanager.View{Block: a.view.Head}, nil
				}
				original := record.Versions[0]
				for i, action := range []txmanager.Action{txmanager.Replay, txmanager.Replace} {
					op := txmanager.Operation{Action: action, ExpectedHash: original.Hash}
					r, err := a.manager.Target(op)
					f.check(err)
					apply := func(p Permission, suffix string) error {
						command := op
						command.Apply, command.ID = true, fmt.Sprintf("manual-%d-%s", i, suffix)
						return a.manager.Apply(command, p.Authorization, io.Discard, func(w io.Writer) error {
							return a.applyTransaction(ctx, w, command)
						})
					}
					other := permit
					other.Authorization = common.Hash{2}
					f.write(a.permit, other)
					if e = a.preview(ctx, io.Discard, op, r); !errors.Is(e, errPermission) {
						t.Fatal(action, "preview with renewed authorization", e)
					}
					if e = apply(other, "renewed"); !errors.Is(e, txmanager.ErrBusy) {
						t.Fatal(action, "apply with renewed authorization", e)
					}
					reduced := permit
					reduced.MaxNetworkFeeWei = new(big.Int)
					f.write(a.permit, reduced)
					if e = a.preview(ctx, io.Discard, op, r); !errors.Is(e, txmanager.ErrBudget) {
						t.Fatal(action, "preview above budget", e)
					}
					if e = apply(reduced, "reduced"); !errors.Is(e, txmanager.ErrBudget) || b.broadcasts != i {
						t.Fatal(action, "apply above budget", e, b.broadcasts)
					}
					f.write(a.permit, permit)
					var preview bytes.Buffer
					f.check(a.preview(ctx, &preview, op, r))
					var report struct{ DuplicateSpend *bool }
					f.check(json.Unmarshal(preview.Bytes(), &report))
					if report.DuplicateSpend == nil || *report.DuplicateSpend || b.broadcasts != i {
						t.Fatal(action, "uncovered preview")
					}
					f.check(apply(permit, "allowed"))
					updated, err := a.manager.Record(0)
					f.check(err)
					if updated.ID != record.ID || updated.PublicationSource != txmanager.Indexed || len(updated.Versions) != i+1 ||
						!bytes.Equal(updated.Versions[0].Raw, original.Raw) || b.broadcasts != i+1 {
						t.Fatal(action, "changed original liability or unexpected broadcast", b.broadcasts)
					}
					var sent types.Transaction
					f.check(sent.UnmarshalBinary(b.raw))
					if sent.Nonce() != 0 || sent.Hash() != updated.Versions[i].Hash || !slices.Equal(sent.BlobHashes(), record.Intent.Publication.VersionedHashes) {
						t.Fatal(action, "wrong nonce, transaction or group")
					}
				}
				if _, e = a.manager.Record(1); !errors.Is(e, pebble.ErrNotFound) {
					t.Fatal("created another nonce", e)
				}
			}
			if scenario == "switch" || scenario == "lost" {
				f.check(a.manager.Close())
				f.open()
				f.check(a.manager.ConfigurePublication(false))
				a.Indexed = false
				permit.Indexed = false
				f.write(a.permit, permit)
				a.TaskDirectory = filepath.Join(f.root, "queue")
				file := filepath.Join(f.root, "config")
				f.write(file, a.Configuration)
				f.check(Enqueue(io.Discard, file, task))
				if err = round(); err == nil || b.broadcasts != 0 || a.intake == nil || a.intake.State != "accepted" {
					t.Fatal("cross-mode spend", err, a.intake)
				}
				retained, e := a.manager.Record(0)
				f.check(e)
				if retained.ID != record.ID || retained.PublicationSource != txmanager.Indexed || retained.Versions[0].SigningAttempts != 1 {
					t.Fatal("changed liability")
				}
			}
		})
	}
	t.Run("Indexed cannot take explicit nonce", func(t *testing.T) {
		f := setup(t)
		a := f.a
		f.write(a.permit, f.permit)
		if e := a.process(t.Context(), task, 0, nil); !errors.Is(e, txmanager.ErrArchive) {
			t.Fatal(e)
		}
		prior, e := a.manager.Record(0)
		f.check(e)
		f.check(a.manager.Close())
		f.open()
		f.check(a.manager.ConfigurePublication(true))
		a.Indexed = true
		f.permit.Indexed = true
		f.write(a.permit, f.permit)
		live := preparedapi.NewLive(nil)
		start := preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
		f.check(live.Extend(start, []preparedapi.Ref{preparedapi.Reference(prepared)}, time.Now().Add(time.Minute)))
		a.source = indexedFixture{Remote: preparedapi.Remote(api.URL), live: live}
		var after string
		if e = a.round(t.Context(), nil, &after, newMonitor(t, f.root)); !errors.Is(e, errSource) {
			t.Fatal(e)
		}
		retained, e := a.manager.Record(0)
		f.check(e)
		if retained.PublicationSource != txmanager.Explicit || retained.ID != prior.ID || retained.Versions[0].Hash != prior.Versions[0].Hash || f.backend.broadcasts != 0 {
			t.Fatal("took explicit nonce")
		}
	})
	t.Run("Indexed backlog and interruption", func(t *testing.T) {
		f := setup(t)
		a, b := f.a, f.backend
		a.Indexed = true
		live := preparedapi.NewLive(nil)
		c := preparedapi.Start(a.view.Network, a.view.SettlementTarget, a.view.Anchor)
		chain := &indexedHistory{Live: live, batches: map[common.Hash]da.Prepared{}, reads: map[uint64]int{}}
		a.source = chain
		var refs []preparedapi.Ref
		parent := c.After
		for h := uint64(1); h <= 67; h++ {
			manifest := m
			manifest.StartHeight = h
			manifest.EndHeight = h
			manifest.ParentBlockID = parent.BlockID
			manifest.LastBlockID = common.Hash{byte(h)}
			manifest.EncodedLength = 1
			manifest.BlobHashesRoot = da.BlobHashRoot(hashes[:1])
			batch, e := manifest.ID()
			f.check(e)
			p := da.Prepared{ID: batch, Manifest: manifest, BlobVersionedHashes: hashes[:1]}
			p.Parent.H = parent.H
			p.Parent.BlockID = parent.BlockID
			chain.batches[batch] = p
			ref := preparedapi.Reference(p)
			refs = append(refs, ref)
			parent = ref.End
			if h == 67 {
				break
			}
			peerCoverage(b, a.view, 0, 1)
			entry := &b.logs[len(b.logs)-1]
			entry.Topics[1] = batch
		}
		// Each group can be carried by the same transaction in the receipt fixture.
		receipt := b.receipts[b.logs[0].TxHash]
		receipt.Logs = nil
		for i := range b.logs {
			receipt.Logs = append(receipt.Logs, &b.logs[i])
		}
		f.check(live.Extend(c, refs[:66], time.Now().Add(time.Minute)))
		_, e := a.discover(t.Context(), false)
		if !errors.Is(e, context.DeadlineExceeded) || a.progress.Published.H != 64 {
			t.Fatal(e, a.progress.Published)
		}
		_, e = a.discover(t.Context(), false)
		f.check(e)
		_, e = a.discover(t.Context(), false)
		f.check(e)
		if a.progress.Published.H != 66 || chain.reads[1] != 1 || chain.reads[65] != 2 || b.broadcasts != 0 {
			t.Fatal(a.progress.Published, chain.reads)
		}
		// Advance to the next request and lose the last peer group underneath
		// its frozen nonce. Only that exact nonce may recover on the new branch.
		b.unfinalized = true
		b.missing = map[common.Hash]bool{refs[66].ID: true}
		c.Version, _ = live.Resume(c)
		f.check(live.Extend(c, refs[66:], time.Now().Add(time.Minute)))
		f.check(a.manager.ConfigurePublication(true))
		f.permit.Indexed = true
		f.write(a.permit, f.permit)
		chain.blob = blobs[0][:]
		monitor := newMonitor(t, f.root)
		var after string
		round := func() error { return a.round(t.Context(), nil, &after, monitor) }
		// Accepted can change after discovery grants backlog credit but before
		// the Builder's next probe. The old prefix cannot admit another Batch.
		a.live = live
		a.readView = func(context.Context) (settlementView, error) {
			next := a.view
			if live.Pending() == 1 {
				next.Anchor.AcceptedID = common.Hash{42}
				next.Anchor.H, next.Anchor.BlockID = refs[0].End.H, refs[0].End.BlockID
			}
			return next, nil
		}
		if e = round(); !errors.Is(e, errViewChanged) || live.Pending() != len(refs) || a.progress.Known {
			t.Fatal("retained credit after Accepted changed", e, live.Pending(), a.progress.Known)
		}
		a.readView = nil
		// The first 66 Batches have genuine confirmed positions in progress.
		// Advance the L1 view, then revoke its proof block while opening the signer.
		previous := a.view.Head
		b.priorHead = types.CopyHeader(previous)
		b.head = types.CopyHeader(previous)
		b.head.Number = big.NewInt(11)
		b.head.ParentHash = previous.Hash()
		f.check(a.manager.Close())
		hook := &openingHook{WorkingKey: signer, hook: func() { b.priorHead.Extra = []byte("replaced coverage") }}
		a.manager, e = txmanager.Open(f.root, a.Domain, a.client, hook)
		f.check(e)
		f.check(a.manager.ConfigurePublication(true))
		if e = round(); !errors.Is(e, errViewChanged) || hook.opens != 1 || hook.calls != 0 || a.progress.Known || b.broadcasts != 0 {
			t.Fatal("pre-sign prefix loss", e, hook.opens, hook.calls)
		}
		if _, e = a.manager.Record(0); !errors.Is(e, pebble.ErrNotFound) {
			t.Fatal("unexpected liability", e)
		}
		// Restore the branch and restart from the provisional Watch.
		b.priorHead = nil
		b.head = previous
		f.check(a.manager.Close())
		f.open()
		f.check(a.manager.ConfigurePublication(true))
		if e = round(); !errors.Is(e, txmanager.ErrArchive) {
			t.Fatal(e)
		}
		pending, e := a.manager.Record(0)
		f.check(e)
		if pending.Intent.Publication.BatchID != refs[66].ID {
			t.Fatal("wrong next batch")
		}
		b.head = types.CopyHeader(a.view.Head)
		b.head.Extra = []byte("replacement")
		receipt.BlockHash = b.head.Hash()
		b.logs = b.logs[:65]
		receipt.Logs = receipt.Logs[:65]
		for i := range b.logs {
			b.logs[i].BlockHash = b.head.Hash()
		}
		b.missing[refs[65].ID] = true
		a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
			return txmanager.View{Block: b.head}, nil
		}
		f.check(round())
		current, e := a.manager.Record(0)
		f.check(e)
		if a.progress.Published != refs[64].End || a.progress.Batch != refs[65].ID || current.ID != pending.ID || b.broadcasts != 1 || current.Versions[0].Hash != pending.Versions[0].Hash {
			t.Fatal("reorg recovery", a.progress.Published, b.broadcasts)
		}
		if _, e = a.manager.Record(1); !errors.Is(e, pebble.ErrNotFound) {
			t.Fatal("allocated past pending nonce", e)
		}
		// Rebuilding a shorter chain confirms other carriers but must still
		// identify the exact deselected nonce in the status file.
		live.Invalidate()
		c.Version = ""
		f.check(live.Extend(c, refs[:65], time.Now().Add(time.Minute)))
		for range 2 {
			e = round()
			if !errors.Is(e, preparedapi.ErrChanged) {
				t.Fatal(e)
			}
			f.check(a.publishStatus(monitor, e))
			state, err := jsonfile.Read[struct {
				CanSend   bool
				LastError string
				Task      struct {
					BatchID               common.Hash
					GroupIndex            uint32
					Nonce, WaitingSeconds *uint64
					Authorization         common.Hash
					Progress              progress
				}
			}](filepath.Join(f.root, "worker.json"))
			f.check(err)
			if state.CanSend || state.LastError != "selection_changed" || state.Task.Progress.Known || state.Task.BatchID != pending.Intent.Publication.BatchID || state.Task.Nonce == nil || *state.Task.Nonce != 0 || state.Task.GroupIndex != 0 || state.Task.WaitingSeconds == nil || state.Task.Authorization != pending.Intent.Authorization {
				t.Fatal("wrong blocker", state)
			}
		}
		live.Invalidate()
		if e = round(); !errors.Is(e, preparedapi.ErrNotAvailable) || b.broadcasts != 1 {
			t.Fatal("sent after loss of selection", e)
		}

	})
	t.Run("authorization", func(t *testing.T) {
		f := setup(t)
		a, ctx, permit, write := f.a, t.Context(), f.permit, f.write

		*permit.FirstGroup = 1
		write(a.permit, permit)
		monitor := newMonitor(t, f.root)
		var after string
		single := Task{BatchID: id, GroupIndex: 0}
		if err := a.round(ctx, &single, &after, monitor); err == nil {
			t.Error("accepted unauthorized singleton")
		}
		if err := a.round(ctx, &Task{BatchID: id, All: true}, &after, monitor); !errors.Is(err, errOutsidePermission) {
			t.Fatal("accepted unauthorized tail", err)
		}
		if k, e := a.manager.NextTask(""); e != nil || k != "" {
			t.Fatal("tracked unauthorized request", k, e)
		}
		if _, err := a.manager.Record(0); !errors.Is(err, pebble.ErrNotFound) {
			t.Fatal("reserved before authorization", err)
		}
		all := Task{BatchID: id, All: true}
		f.backend.mask.SetInt64(63)
		if err := a.round(ctx, &all, &after, monitor); !errors.Is(err, errCarrierUnavailable) || a.result.State != "pending" || !slices.Equal(a.result.MissingGroups, []uint32{0, 1}) {
			t.Fatal("accepted bitmap without peer carrier")
		}
		if _, err := a.manager.Record(0); !errors.Is(err, pebble.ErrNotFound) {
			t.Fatal("signed without peer evidence", err)
		}
		peerCoverage(f.backend, a.view, 0, 6)
		if err := a.round(ctx, &all, &after, monitor); !errors.Is(err, txmanager.ErrArchive) {
			t.Fatal("authorized tail failed before archive", err)
		}
		r, err := a.manager.Record(0)
		if err != nil || r.Intent.Publication.Offset != 6 || !slices.Equal(r.Intent.Publication.VersionedHashes, hashes[6:]) || a.result.Covered != 6 {
			t.Fatal("wrong group for tail-only permission", err, a.result)
		}
	})
	t.Run("missing batch", func(t *testing.T) {
		f := setup(t)
		a, ctx, permit, write := f.a, t.Context(), f.permit, f.write
		check := f.check

		write(a.permit, permit)
		file := filepath.Join(f.root, "config")
		write(file, a.Configuration)
		missing := Task{BatchID: common.Hash{1}, GroupIndex: 1}
		for _, q := range []Task{missing, task} {
			check(Enqueue(io.Discard, file, q))
		}
		check(a.ingest(ctx))
		if a.intake.Task != task || a.intake.State != "accepted" {
			t.Fatal("ready range blocked", a.intake)
		}
		if err := a.ingest(ctx); err == nil || a.intake.Task != missing || a.intake.State != "waiting" {
			t.Fatal("lost deferred range", err)
		}
	})
	for _, scenario := range []string{"budget", "partial", "retire", "retire tail", "queue", "reorg", "blocked peer", "replacement", "success", "failure", "compact failure"} {
		t.Run(scenario, func(t *testing.T) {
			f := setup(t)
			ctx, a, permit, backend := t.Context(), f.a, f.permit, f.backend
			open, write, check := f.open, f.write, f.check
			head, view := a.view.Head, a.view
			v := txmanager.View{Block: head}
			var err error
			task := Task{BatchID: id}
			want := 6
			switch scenario {
			case "compact failure", "retire tail":
				backend.mask.SetInt64(63)
				task.GroupIndex = 1
				want = 3
			case "budget":
				permit.MaxNetworkFeeWei = big.NewInt(3000000 + 4*2*131072)
			case "queue", "reorg":
				backend.unfinalized = true

				file := filepath.Join(f.root, "config")
				write(file, a.Configuration)
				for _, g := range []uint32{0, 1, 0} {
					check(Enqueue(io.Discard, file, Task{BatchID: id, GroupIndex: g}))
				}
			}
			write(a.permit, permit)
			var after string
			var monitor *telemetry.Worker
			if scenario == "queue" || scenario == "reorg" {
				monitor = newMonitor(t, f.root)
				err = a.round(ctx, nil, &after, monitor)
			} else {

				err = a.process(ctx, task, 0, nil)
			}
			if scenario == "budget" {
				if !errors.Is(err, txmanager.ErrBudget) {
					t.Fatal(err)
				}
				if _, err = a.manager.Record(0); !errors.Is(err, pebble.ErrNotFound) {
					t.Fatal("budget allocated nonce")
				}
				if err = a.process(ctx, Task{BatchID: id, GroupIndex: 1}, 0, nil); !errors.Is(err, txmanager.ErrArchive) {
					t.Fatal(err)
				}
				record, e := a.manager.Record(0)
				check(e)
				if record.Intent.Publication.Offset != 6 || len(record.Intent.Publication.VersionedHashes) != 3 {
					t.Fatal("wrong tail")
				}
				return
			}
			if !errors.Is(err, txmanager.ErrArchive) {
				t.Fatal("expected frozen transaction", err)
			}
			record, err := a.manager.Record(0)
			check(err)
			pub := record.Intent.Publication
			if pub.Offset != 6*task.GroupIndex || !slices.Equal(pub.VersionedHashes, hashes[int(pub.Offset):int(pub.Offset)+want]) || len(record.Versions) != 1 || record.Versions[0].SigningAttempts != 1 || backend.broadcasts != 0 {
				t.Fatal("wrong publication", pub)
			}
			version := record.Versions[0]
			tx, err := version.Request()
			check(err)
			if version.Reservation.BlobGas != uint64(want)*131072 || version.Reservation.OperatingTotalWei.Cmp(tx.Cost()) != 0 {
				t.Fatal("incorrect range exposure", version.Reservation)
			}
			if scenario == "queue" || scenario == "reorg" {
				// Background observation of the tail cannot take the first group's nonce.
				if e := a.round(ctx, nil, &after, monitor); e != nil && !errors.Is(e, txmanager.ErrArchive) {
					t.Fatal(e)
				}
				a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) { return v, nil }
				op := txmanager.Operation{Action: txmanager.Replay, ExpectedHash: version.Hash, Apply: true, ID: "send-first"}
				check(a.manager.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) }))
				backend.nonce = 1
				backend.mask.SetInt64(63)
				if scenario == "reorg" {
					// A slow historical lookup must not hide the local full receipt.
					backend.stallFinal = t.Context().Done()
					a.manager.Policy.RPCTimeout = 500 * time.Millisecond

				}
				data, e := event.Inputs.NonIndexed().Pack(uint32(0))
				check(e)
				backend.receipts[version.Hash] = &types.Receipt{TxHash: version.Hash, BlockNumber: head.Number, BlockHash: head.Hash(), Status: 1, GasUsed: 50000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: uint64(want) * 131072, BlobGasPrice: big.NewInt(1), Logs: []*types.Log{{Address: view.Address, Topics: []common.Hash{event.ID, id}, Data: data, TxHash: version.Hash, BlockHash: head.Hash(), BlockNumber: 10}}}
				check(a.round(ctx, nil, &after, monitor))
				next, e := a.manager.Record(1)
				check(e)
				nextTx, e := next.Versions[0].Request()
				check(e)
				if !isCompact(nextTx) {
					t.Fatal("expected compact continuation")
				}
				if scenario == "queue" {
					a.reported = a.position(id, 1)
					check(a.reported.load(a.manager))
					log := backend.receipts[version.Hash].Logs[0]
					log.Data, e = event.Inputs.NonIndexed().Pack(uint32(1))
					check(e)
					if (&publicationAction{publicationRound: a, task: a.reported}).compactEvidence(ctx, 1, head, &backend.mask) {
						t.Fatal("wrong group on the only local Full granted Compact eligibility")
					}
					backend.unfinalized = false
					if !(&publicationAction{publicationRound: a, task: a.reported}).compactEvidence(ctx, 1, head, &backend.mask) {
						t.Fatal("failed to use independent finalized coverage")
					}
					backend.unfinalized = true
					log.Data = data
				}
				if scenario == "reorg" {
					if next.Intent.Publication.Offset != 6 || len(nextTx.BlobHashes()) != 3 {
						t.Fatal("wrong tail group")
					}
					backend.nonce = 0
					backend.mask.SetInt64(0)
					backend.head = types.CopyHeader(head)
					backend.head.Extra = []byte("new branch")
					delete(backend.receipts, version.Hash)

					high := Task{BatchID: id, GroupIndex: 1}
					e = a.round(ctx, &high, &after, monitor)
					if !errors.Is(e, txmanager.ErrBusy) || !strings.Contains(e.Error(), "resolve nonce 0 before compact nonce 1") || a.reported != nil && !a.reported.RegistrationMissingSince.IsZero() {
						t.Fatal("higher nonce misreported registration loss", e)
					}
					snap, e := a.manager.Snapshot(0, nil)
					check(e)
					if snap.Pending != 2 || snap.NextNonce != 0 {
						t.Fatal("lost pending liabilities", snap)
					}
					return
				}
				if next.Intent.Publication.Offset != 6 || !slices.Equal(next.Intent.Publication.VersionedHashes, hashes[6:]) {
					t.Fatal("fragmented second interval", next.Intent.Publication)
				}
			}
			check(a.manager.Close())
			a.Prepared = ""

			open()
			saved := a.position(id, task.GroupIndex)
			check(saved.load(a.manager))
			if saved.Nonce == nil || *saved.Nonce != 0 || !saved.matches(pub) || !slices.Equal(saved.SignedVersions, []common.Hash{version.Hash}) {
				t.Fatal("lost group on restart")
			}
			if scenario == "queue" {
				return
			}
			if scenario == "failure" || scenario == "success" || scenario == "compact failure" {
				a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) { return v, nil }
				op := txmanager.Operation{Action: txmanager.Replay, ExpectedHash: version.Hash, ID: "broadcast", Apply: true}
				check(a.manager.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) }))
				backend.nonce = 1
				receipt := &types.Receipt{TxHash: version.Hash, BlockHash: head.Hash(), BlockNumber: head.Number, Logs: []*types.Log{}, GasUsed: 50000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: uint64(want) * 131072, BlobGasPrice: big.NewInt(1)}
				if scenario == "success" {
					data, e := event.Inputs.NonIndexed().Pack(uint32(0))
					check(e)
					receipt.Status = 1
					receipt.Logs = []*types.Log{{Address: view.Address, Topics: []common.Hash{event.ID, id}, Data: data, TxHash: version.Hash, BlockHash: head.Hash(), BlockNumber: 10}}
					backend.mask.SetInt64(63)
				}
				if scenario == "compact failure" {
					if !isCompact(tx) {
						t.Fatal("expected compact transaction")
					}
					// A reverted call consumes the nonce even though the
					// finalized registration remains valid.
					backend.head = types.CopyHeader(head)
					backend.head.ParentHash, backend.head.Number = head.Hash(), big.NewInt(11)
					a.view.Head, v.Block = backend.head, backend.head
					receipt.BlockHash, receipt.BlockNumber = backend.head.Hash(), backend.head.Number
				}
				backend.receipts[version.Hash] = receipt

				for range 2 {
					n, e := a.manager.Reconcile(ctx, v)
					check(e)
					e = a.process(ctx, task, n, nil)
					if scenario == "success" {
						check(e)
					} else if e == nil {
						t.Fatal("reused authorization after failed receipt")
					}
				}
				snapshot, e := a.manager.Snapshot(0, nil)
				check(e)
				if snapshot.Pending != 0 || snapshot.Counters.Inclusion != 1 || snapshot.Counters.CanonicalFeeWei.Int64() != 100000+int64(want)*131072 || backend.broadcasts != 1 {
					t.Fatal("wrong range charge", snapshot)
				}
				o := a.position(id, task.GroupIndex)
				check(o.load(a.manager))
				if (o.Included != nil) != (scenario == "success") || o.Included != nil && o.Included.TxHash != version.Hash {
					t.Fatal("inconsistent group receipt")
				}
				if scenario == "compact failure" {
					permit.Authorization = common.Hash{2}
					write(a.permit, permit)
					a.Prepared = api.URL
					a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) {
						return v, txmanager.ErrArchive
					}
					if e := a.process(ctx, task, 1, nil); !errors.Is(e, txmanager.ErrArchive) {
						t.Fatal("failed to renew compact position", e)
					}
					fresh, e := a.manager.Record(1)
					check(e)
					renewed, e := fresh.Versions[0].Request()
					check(e)
					if !isCompact(renewed) || renewed.Nonce() != 1 || fresh.Intent.Authorization != permit.Authorization {
						t.Fatal("renewal must use the current registration at a new nonce")
					}
				}
				return
			}
			addPeer := func(offset, count uint32) { peerCoverage(f.backend, view, offset, count) }
			op := txmanager.Operation{Action: txmanager.ActionReconcile, RetireUnexposed: true, ExpectedHash: version.Hash}
			backend.mask.SetInt64(4)
			if e := a.process(ctx, task, 0, nil); e == nil || backend.broadcasts != 0 {
				t.Fatal("partial bitmap did not pause")
			}
			if err := a.retire(ctx, io.Discard, op, record); err == nil {
				t.Fatal("retired with incomplete coverage")
			}
			if scenario == "partial" {
				return
			}
			if scenario == "blocked peer" {
				backend.mask.SetInt64(63)
				addPeer(6, 3)
				tail := a.position(id, 1)
				check(tail.saveTracked(a.manager, true))
				monitor := newMonitor(t, f.root)
				for range 2 {
					if e := a.round(ctx, nil, &after, monitor); e == nil {
						t.Fatal("missing evidence")
					}
				}
				check(tail.load(a.manager))
				if tail.Included == nil || tail.Included.TxHash != backend.logs[0].TxHash || backend.broadcasts != 0 {
					t.Fatal("stalled coverage behind unavailable carrier")
				}
				return
			}
			backend.mask.SetInt64(0)
			addPeer(pub.Offset, uint32(want))
			check(a.process(ctx, task, 0, nil))
			if a.recoveryReason() != "operator_recovery_required" || backend.broadcasts != 0 {
				t.Fatal("unexposed duplicate not paused")
			}
			if scenario == "retire" || scenario == "retire tail" {
				original := backend.logs[0]
				fake := slices.Clone(pub.VersionedHashes)
				fake[len(fake)-1][31] ^= 1
				peer := types.NewTx(&types.BlobTx{ChainID: uint256.NewInt(777), To: view.Address, BlobHashes: fake})
				backend.peers[peer.Hash()] = peer
				backend.logs[0].TxHash = peer.Hash()
				backend.receipts[peer.Hash()] = &types.Receipt{Status: 1, TxHash: peer.Hash(), BlockHash: head.Hash(), BlockNumber: head.Number, Logs: []*types.Log{&backend.logs[0]}}
				delete(backend.receipts, original.TxHash)
				if err := a.retire(ctx, io.Discard, op, record); err == nil {
					t.Fatal("retired with wrong last peer hash")
				}
				backend.logs[0] = original
				receipt := &types.Receipt{Status: 1, TxHash: original.TxHash, BlockHash: common.Hash{99}, BlockNumber: head.Number, Logs: []*types.Log{&original}}
				backend.receipts[original.TxHash] = receipt
				if err := a.retire(ctx, io.Discard, op, record); err == nil {
					t.Fatal("retired with orphaned carrier")
				}
				receipt.BlockHash = head.Hash()
				var preview bytes.Buffer
				check(a.retire(ctx, &preview, op, record))
				var evidence struct {
					Carrier common.Hash
					Record  txmanager.PublicRecord
				}
				check(json.Unmarshal(preview.Bytes(), &evidence))
				if evidence.Carrier != original.TxHash || evidence.Record.ID != record.ID {
					t.Fatal("wrong retirement evidence")
				}
				if _, err := a.manager.Record(0); err != nil {
					t.Fatal("preview released nonce")
				}
				op.Apply, op.ID = true, "retire-group"
				check(a.manager.Apply(op, common.Hash{}, io.Discard, func(out io.Writer) error { return a.retire(ctx, out, op, record) }))
				check(a.manager.Close())
				open()
				if _, err := a.manager.Record(0); !errors.Is(err, pebble.ErrNotFound) {
					t.Fatal(err)
				}
				check(saved.load(a.manager))
				if saved.Included == nil || saved.Nonce != nil || len(saved.SignedVersions) != 0 || a.recoveryReason() != "" {
					t.Fatal("retirement did not detach group")
				}
				return
			}
			op = txmanager.Operation{Action: txmanager.Replay, ExpectedHash: version.Hash, AcknowledgeDuplicate: true}
			if scenario == "replacement" {
				op.Action = txmanager.Replace
			}
			if err := a.preview(ctx, io.Discard, op, record); err == nil {
				t.Fatal("acknowledgement cannot grant duplicate spend permission")
			}
			op.AcknowledgeDuplicate = false
			permit.AllowDuplicateSpend = true
			write(a.permit, permit)
			if err := a.preview(ctx, io.Discard, op, record); err == nil {
				t.Fatal("unacknowledged duplicate")
			}
			op.AcknowledgeDuplicate = true
			if err := a.preview(ctx, io.Discard, op, record); err == nil {
				t.Fatal("cannot spend unexposed duplicate")
			}
			backend.mask.SetInt64(0)
			backend.logs = nil
			check(a.preview(ctx, io.Discard, op, record))
			a.archive = func(*publicationAction, context.Context, *types.Transaction) (txmanager.View, error) { return v, nil }
			beforeReplacement, e := a.reported.tracked(true)
			check(e)
			op.Apply, op.ID = true, "replay-range"
			check(a.manager.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) }))
			if scenario == "replacement" {
				var replacement types.Transaction
				check(replacement.UnmarshalBinary(backend.raw))
				if backend.broadcasts != 1 || replacement.Nonce() != tx.Nonce() || replacement.Gas() != tx.Gas() || replacement.BlobGasFeeCap().Cmp(tx.BlobGasFeeCap()) <= 0 || !slices.Equal(tx.BlobHashes(), replacement.BlobHashes()) || !slices.Equal(tx.Data(), replacement.Data()) || !slices.Equal(tx.BlobTxSidecar().Proofs, replacement.BlobTxSidecar().Proofs) {
					t.Fatal("replacement did not retain frozen range and raise fees")
				}
				// Crash after the replacement is broadcast but before watches
				// learn its hash. Only local receipts are available on restart.
				check(a.manager.SaveTrackedTasks(beforeReplacement))
				check(a.manager.Close())
				open()
				backend.logs = nil
				backend.mask.SetInt64(63)
				backend.nonce = 1
				data, e := event.Inputs.NonIndexed().Pack(uint32(0))
				check(e)
				h := replacement.Hash()
				backend.receipts[h] = &types.Receipt{TxHash: h, BlockNumber: head.Number, BlockHash: head.Hash(), Status: 1, GasUsed: 50000, EffectiveGasPrice: big.NewInt(2), BlobGasUsed: replacement.BlobGas(), BlobGasPrice: big.NewInt(1), Logs: []*types.Log{{Address: view.Address, Topics: []common.Hash{event.ID, id}, Data: data, TxHash: h, BlockHash: head.Hash(), BlockNumber: 10}}}
				n, e := a.manager.Reconcile(ctx, v)
				check(e)
				_, e = a.nextRequested(ctx, &task, n, nil)
				check(e)
				if len(a.result.Carriers) != 1 || !a.result.Carriers[0].Local || a.result.Carriers[0].TxHash != h || a.result.Covered != 6 {
					t.Fatal("lost replacement attribution", a.result)
				}
				return
			}
			if backend.broadcasts != 1 || !slices.Equal(backend.raw, version.Raw) {
				t.Fatal("changed frozen request after restart")
			}
		})
	}
}
