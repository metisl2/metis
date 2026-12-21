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
	a := account{view: settlementView{Chain: &chain, Head: &types.Header{}}}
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
	*versionReceiptRPC
	mask        big.Int
	unfinalized bool
	slowFinal   bool
	peers       map[common.Hash]*types.Transaction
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
		if r.unfinalized {
			var ref rpc.BlockNumberOrHash
			if json.Unmarshal(v, &ref) == nil && ref.BlockHash != nil && *ref.BlockHash == r.GetBlockByNumber("finalized", false).Hash() {
				if r.slowFinal {
					time.Sleep(time.Second)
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
	m := da.BatchManifest{NetworkInstanceID: common.Hash{17}, EncodedLength: 8*da.BlobCapacity + 2, BlobHashesRoot: da.BlobHashRoot(hashes)}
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
			if _, e := fmt.Sscanf(r.URL.Path, "/blobs/%d", &index); e != nil {
				http.NotFound(w, r)
				return
			}
			if index == 4 {
				index = 5
			}
			_, _ = w.Write(blobs[index][:])
		}))
		defer wrong.Close()
		if _, _, e := readPublication(t.Context(), wrong.URL, prepared, 0, false); e == nil {
			t.Fatal("accepted substituted interior Blob")
		}
	})
	contract, err := registryABI()
	check(err)
	event := contract.Events["DAPublished"]
	task := Task{BatchID: id, GroupIndex: 1}
	type fixture struct {
		server  *rpc.Server
		a       *account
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
		a := account{client: client, view: view, permit: filepath.Join(root, "permit"), Configuration: cfg}
		open := func() {
			var e error
			a.manager, e = txmanager.Open(root, domain, client, signer, a.authorize)
			check(e)
			a.manager.BeforeBroadcast = func(context.Context, *types.Transaction) (txmanager.View, error) { return v, txmanager.ErrArchive }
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

		if err := a.process(ctx, task, 0, nil, txmanager.Operation{}); !errors.Is(err, txmanager.ErrArchive) {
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
		if err := a.process(ctx, task, 0, nil, txmanager.Operation{}); !errors.Is(err, errRegistrationMissing) || a.task.RegistrationMissingSince.IsZero() {
			t.Fatal("unreported registration loss", err)
		}
		since := a.task.RegistrationMissingSince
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
		if err := a.process(ctx, task, 0, nil, txmanager.Operation{}); !errors.Is(err, txmanager.ErrArchive) || !a.task.RegistrationMissingSince.IsZero() {
			t.Fatal("failed to resume", err)
		}
		// Recovered registration permits a fee bump, never a method change.
		p.MaxNetworkFeeWei = p.CumulativeBudgetWei
		f.write(a.permit, p)
		a.manager.BeforeBroadcast = func(context.Context, *types.Transaction) (txmanager.View, error) {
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
		f.backend.mask.SetInt64(63)
		f.backend.unfinalized, f.backend.slowFinal = true, true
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
		if isCompact(tx) || len(r.Versions[0].Raw) == 0 {
			t.Fatal("expected full signature")
		}
	})
	t.Run("unfinalized peer", func(t *testing.T) {
		f := setup(t)
		f.backend.mask.SetInt64(63)
		f.backend.unfinalized = true
		f.write(f.a.permit, f.permit)

		if err := f.a.process(t.Context(), task, 0, nil, txmanager.Operation{}); !errors.Is(err, txmanager.ErrArchive) {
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

		a.resident = true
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
				a.resident = true
				file := filepath.Join(f.root, "config")
				write(file, a.Configuration)
				for _, g := range []uint32{0, 1, 0} {
					check(Enqueue(io.Discard, file, Task{BatchID: id, GroupIndex: g}))
				}
			}
			write(a.permit, permit)
			var after string
			var monitor *telemetry.Worker
			if a.resident {
				monitor = newMonitor(t, f.root)
				err = a.round(ctx, nil, &after, monitor)
			} else {

				err = a.process(ctx, task, 0, nil, txmanager.Operation{})
			}
			if scenario == "budget" {
				if !errors.Is(err, txmanager.ErrBudget) {
					t.Fatal(err)
				}
				if _, err = a.manager.Record(0); !errors.Is(err, pebble.ErrNotFound) {
					t.Fatal("budget allocated nonce")
				}
				if err = a.process(ctx, Task{BatchID: id, GroupIndex: 1}, 0, nil, txmanager.Operation{}); !errors.Is(err, txmanager.ErrArchive) {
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
				a.manager.BeforeBroadcast = func(context.Context, *types.Transaction) (txmanager.View, error) { return v, nil }
				op := txmanager.Operation{Action: txmanager.Replay, ExpectedHash: version.Hash, Apply: true, ID: "send-first"}
				check(a.manager.Apply(op, permit.Authorization, io.Discard, func(out io.Writer) error { return a.applyTransaction(ctx, out, op) }))
				backend.nonce = 1
				backend.mask.SetInt64(63)
				if scenario == "reorg" {
					// A slow historical lookup must not hide the local full receipt.
					backend.slowFinal = true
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
					a.task = a.position(id, 1)
					check(a.task.load(a.manager))
					log := backend.receipts[version.Hash].Logs[0]
					log.Data, e = event.Inputs.NonIndexed().Pack(uint32(1))
					check(e)
					if a.compactEvidence(ctx, 1, head, &backend.mask) {
						t.Fatal("wrong group on the only local Full granted Compact eligibility")
					}
					backend.unfinalized = false
					if !a.compactEvidence(ctx, 1, head, &backend.mask) {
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
					a.resident = false
					high := Task{BatchID: id, GroupIndex: 1}
					e = a.round(ctx, &high, &after, monitor)
					if !errors.Is(e, txmanager.ErrBusy) || !strings.Contains(e.Error(), "resolve nonce 0 before compact nonce 1") || a.task != nil && !a.task.RegistrationMissingSince.IsZero() {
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
				a.manager.BeforeBroadcast = func(context.Context, *types.Transaction) (txmanager.View, error) { return v, nil }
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
				a.resident = true
				for range 2 {
					n, e := a.manager.Reconcile(ctx, v)
					check(e)
					e = a.process(ctx, task, n, nil, txmanager.Operation{})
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
					a.manager.BeforeBroadcast = func(context.Context, *types.Transaction) (txmanager.View, error) { return v, txmanager.ErrArchive }
					if e := a.process(ctx, task, 1, nil, txmanager.Operation{}); !errors.Is(e, txmanager.ErrArchive) {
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
			if e := a.process(ctx, task, 0, nil, txmanager.Operation{}); e == nil || backend.broadcasts != 0 {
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
			check(a.process(ctx, task, 0, nil, txmanager.Operation{}))
			if !a.task.operatorRecoveryRequired || backend.broadcasts != 0 {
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
				if saved.Included == nil || saved.Nonce != nil || len(saved.SignedVersions) != 0 {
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
			a.manager.BeforeBroadcast = func(context.Context, *types.Transaction) (txmanager.View, error) { return v, nil }
			beforeReplacement, e := a.task.tracked(true)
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
