package rpc_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"reflect"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	gethrlp "github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/protocol"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/state"
	"github.com/metisl2/metis/txpool"
)

func readArchiveFile(t *testing.T, root *os.Root, name string) []byte {
	t.Helper()
	raw, err := root.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func equalJSON(t *testing.T, what string, got, want []byte) {
	t.Helper()
	if string(got) == "null" {
		got = nil
	}
	if !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) || (got == nil) != (want == nil) {
		t.Fatalf("%s differs from archive", what)
	}
}

func readReplayWitness(t *testing.T, client *rpc.Client, h uint64, in *metisrpc.ReplayInput) []byte {
	t.Helper()
	var witness []byte

	for part := range uint64(in.WitnessParts) {
		var raw hexutil.Bytes
		if err := client.CallContext(t.Context(), &raw, "metis_getReplayWitness", hexutil.Uint64(h), hexutil.Uint64(part)); err != nil {
			t.Fatal(err)
		}
		if len(raw) == 0 || len(raw) > int(in.WitnessPartBytes) {
			t.Fatalf("height %d part %d has %d bytes", h, part, len(raw))
		}
		witness = append(witness, raw...)
	}

	if uint64(len(witness)) != uint64(in.WitnessLength) || crypto.Keccak256Hash(witness) != in.WitnessHash {
		t.Fatalf("height %d witness parts differ from length and hash", h)
	}
	return witness
}

// The parent openings of a height authenticate under its result header
// alone: the execution header under the header's execution hash, the
// published source leaf under the consensus root, and L1Origin's account and
// header slot under the execution root.
func checkReplayParent(t *testing.T, client *rpc.Client, instance common.Hash, head protocol.Head, result protocol.ResultHeader, source common.Hash) {
	t.Helper()
	var resume metisrpc.ReplayParent
	if err := client.CallContext(t.Context(), &resume, "metis_getReplayParent", hexutil.Uint64(head.H)); err != nil {
		t.Fatalf("height %d resume: %v", head.H, err)
	}
	if want, err := protocol.MarshalSSZ(&result); err != nil || !bytes.Equal(resume.Header, want) {
		t.Fatalf("height %d result header differs: %v", head.H, err)
	}
	var execution types.Header
	if err := gethrlp.DecodeBytes(resume.ExecutionHeader, &execution); err != nil {
		t.Fatal(err)
	}
	if crypto.Keccak256Hash(resume.ExecutionHeader) != result.ExecutionHash ||
		execution.Number.Uint64() != head.E || execution.Root != head.ExecutionRoot ||
		result.ConsensusRoot != head.ConsensusRoot {
		t.Fatalf("height %d execution header does not give the head", head.H)
	}
	var frontier state.Frontier
	if err := gethrlp.DecodeBytes(resume.SourceFrontier, &frontier); err != nil {
		t.Fatal(err)
	}
	if _, err := state.OpenFrontier(protocol.NetworkInstanceID(instance), state.ConsensusStateRoot(head.ConsensusRoot), frontier); err != nil {
		t.Fatalf("height %d source frontier: %v", head.H, err)
	}
	if len(frontier.Leaves) != 1 || frontier.Leaves[0].Hash != state.TypedLeaf(frontier.Leaves[0].Path, genesis.SourceAnchorNamespace, protocol.Hash(source)) {
		t.Fatalf("height %d source frontier does not open the published source", head.H)
	}
	nodes := rawdb.NewMemoryDatabase()

	for _, node := range resume.OriginNodes {
		if err := nodes.Put(crypto.Keccak256(node), node); err != nil {
			t.Fatal(err)
		}
	}

	origin := genesis.OriginAddress()
	raw, err := trie.VerifyProof(head.ExecutionRoot, crypto.Keccak256(origin[:]), nodes)
	if err != nil || raw == nil {
		t.Fatalf("height %d L1Origin account: %v", head.H, err)
	}
	var account types.StateAccount
	if err := gethrlp.DecodeBytes(raw, &account); err != nil {
		t.Fatal(err)
	}

	// The header slot holds latestSequence, and is absent while that is zero.
	header, err := trie.VerifyProof(account.Root, crypto.Keccak256(make([]byte, 32)), nodes)
	if err != nil {
		t.Fatalf("height %d L1Origin header slot: %v", head.H, err)
	}
	var packed []byte

	if header != nil {
		if err := gethrlp.DecodeBytes(header, &packed); err != nil {
			t.Fatal(err)
		}
	}
	latest := common.BytesToHash(packed).Big().Uint64() % genesis.OriginCapacity()

	// The network identity at slot 1, then the four slots of the latest
	// record in the array from slot 2 on. None of them is zero.
	slots := []uint64{1}
	for i := range uint64(4) {
		slots = append(slots, 2+4*latest+i)
	}

	for _, index := range slots {
		slot := common.BigToHash(new(big.Int).SetUint64(index))
		value, err := trie.VerifyProof(account.Root, crypto.Keccak256(slot[:]), nodes)
		if err != nil || value == nil {
			t.Fatalf("height %d L1Origin slot %d: %v", head.H, index, err)
		}
	}
}

func itoa(h uint64) string { return strconv.FormatUint(h, 10) }

func rpcCode(err error) int {
	if code, ok := errors.AsType[rpc.Error](err); ok {
		return code.ErrorCode()
	}
	return 0
}

// The replay inputs served for each height are the bytes the archive was exported as,
// and the source state matches the node's own replay through that height.
func TestReplayInputRPC(t *testing.T) {
	const last = 8
	defer metisrpc.SetReplayWitnessPartBytes(4096)()
	n, archive := openIntervalArchive(t, "../spec/testvectors/wallet-interval/history.tar.gz")
	pool, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	var config metisrpc.ReplayConfig
	for name, dst := range map[string]*hexutil.Bytes{
		"manifest.json": &config.Manifest, "authority.json": &config.Authority,
		"evidence.json": &config.Evidence, "commitments.json": &config.Commitments,
	} {
		*dst = readArchiveFile(t, archive, name)
	}
	server, err := metisrpc.NewServer(n.InstalledView, pool, nil, metisrpc.WithReplayConfig(config))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := rpc.DialInProc(server)
	t.Cleanup(client.Close)

	var gotConfig metisrpc.ReplayConfig
	if err := client.CallContext(t.Context(), &gotConfig, "metis_getReplayConfig"); err != nil {
		t.Fatal(err)
	}

	for name, got := range map[string][]byte{
		"manifest.json": gotConfig.Manifest, "authority.json": gotConfig.Authority,
		"evidence.json": gotConfig.Evidence, "commitments.json": gotConfig.Commitments,
	} {
		if want := readArchiveFile(t, archive, name); len(want) == 0 || !bytes.Equal(got, want) {
			t.Fatalf("%s differs from network directory", name)
		}
	}

	served := map[uint64]*metisrpc.ReplayInput{}
	var instance common.Hash
	var multipart, pending, normal, history, inherited bool

	for h := uint64(1); h <= last; h++ {
		if err := n.ReplayDirectory(t.Context(), archive.Name(), h, nil); err != nil {
			t.Fatal(err)
		}
		var in metisrpc.ReplayInput
		if err := client.CallContext(t.Context(), &in, "metis_getReplayInput", hexutil.Uint64(h)); err != nil {
			t.Fatalf("height %d: %v", h, err)
		}
		served[h] = &in
		name := func(suffix string) string { return itoa(h) + suffix }
		if in.Head != n.Head() {
			t.Fatalf("height %d head differs", h)
		}
		if in.Record == nil || !bytes.Equal(*in.Record, readArchiveFile(t, archive, name(".ssz"))) {
			t.Fatalf("height %d record differs", h)
		}
		if !bytes.Equal(readReplayWitness(t, client, h, &in), readArchiveFile(t, archive, name(".witness.rlp"))) {
			t.Fatalf("height %d witness differs", h)
		}
		multipart = multipart || in.WitnessParts > 1
		r, err := protocol.DecodeRecord(*in.Record)
		if err != nil {
			t.Fatal(err)
		}
		// The unsigned form is the same record without its signatures.
		unsigned, err := r.ReplayInputs()
		if err != nil {
			t.Fatal(err)
		}
		if want, err := protocol.MarshalSSZ(&unsigned); err != nil || !bytes.Equal(in.Replay, want) {
			t.Fatalf("height %d unsigned record differs: %v", h, err)
		}
		isNormal := protocol.CommitResult(r.Header.Kind) == protocol.Normal
		normal = normal || isNormal
		wantHeader := readArchiveFile(t, archive, name(".header.rlp"))
		var header []byte
		if in.Header != nil {
			header = *in.Header
		}
		if !bytes.Equal(header, wantHeader) || (in.Header == nil) != (wantHeader == nil) || (in.Header != nil) != isNormal {
			t.Fatalf("height %d header differs", h)
		}
		if in.CandidateHeader != nil {
			t.Fatalf("height %d has no rejected candidate", h)
		}

		// The requests of a NORMAL are those archived with it; other heights
		// of this archive have no header and so no list.
		var wantRequests []hexutil.Bytes
		if raw := readArchiveFile(t, archive, name(".requests.json")); raw != nil {
			if err := json.Unmarshal(raw, &wantRequests); err != nil {
				t.Fatal(err)
			}
		}
		if (in.Requests != nil) != isNormal || len(in.Requests) != len(wantRequests) {
			t.Fatalf("height %d requests differ from archive", h)
		}

		for i, request := range in.Requests {
			if !bytes.Equal(request, wantRequests[i]) {
				t.Fatalf("height %d request %d differs from archive", h, i)
			}
		}

		wantHistory := readArchiveFile(t, archive, name(".history.json"))
		equalJSON(t, "history "+itoa(h), in.History, wantHistory)
		history = history || wantHistory != nil
		inherited = inherited || wantHistory == nil

		// The publication matches the node's replayed source and opens its SSZ input.
		p, status := in.Published, n.SourceStatus()
		if p.AnchorRoot != status.Published || uint64(p.Slot) != status.BeaconSlot ||
			uint64(p.Number) != status.ExecutionNumber || uint64(p.Time) != status.L1ExecutionTime {
			t.Fatalf("height %d publication differs from replay", h)
		}
		if root, err := genesis.AnchorInputRoot(p.Input); err != nil || root != p.AnchorRoot {
			t.Fatalf("height %d anchor input root: %v", h, err)
		}
		if isNormal && p.AnchorRoot != r.Open.PublicationPlan {
			t.Fatalf("height %d NORMAL did not publish its plan", h)
		}
		var anchor protocol.SourcePublication
		err = client.CallContext(t.Context(), &anchor, "metis_getPublishedAnchor", hexutil.Uint64(h), p.Execution)
		if err != nil || anchor.AnchorRoot != p.AnchorRoot || anchor.BeaconRoot != p.Finalized || anchor.StateRoot != p.State ||
			anchor.BaseFee.Cmp(p.BaseFee.ToInt()) != 0 || anchor.BlobBaseFee.Cmp(p.BlobFee.ToInt()) != 0 ||
			!bytes.Equal(anchor.ForkVersion[:], p.ForkVersion) {
			t.Fatalf("height %d publication differs from metis_getPublishedAnchor: %v", h, err)
		}

		// Pending: when the record at h plans a source other than the one
		// published at h, the newest archived History at or before h that
		// plans it. A record that returns to the published source leaves
		// nothing pending.
		var wantPending []byte

		for k := h; k >= 1 && r.Open.PublicationPlan != p.AnchorRoot; k-- {
			raw := readArchiveFile(t, archive, itoa(k)+".history.json")
			if raw == nil {
				continue
			}
			planned, err := protocol.DecodeRecord(readArchiveFile(t, archive, itoa(k)+".ssz"))
			if err != nil {
				t.Fatal(err)
			}
			if planned.Open.PublicationPlan == r.Open.PublicationPlan {
				wantPending = raw
			}
			break
		}

		equalJSON(t, "pending history "+itoa(h), in.PendingHistory, wantPending)
		instance = r.Open.NetworkInstanceID
		checkReplayParent(t, client, instance, in.Head, r.Header, p.AnchorRoot)
		pending = pending || wantPending != nil
	}

	if !multipart || !pending || !normal || !history || !inherited {
		t.Fatalf("archive coverage: multipart %v pending %v normal %v history %v inherited %v", multipart, pending, normal, history, inherited)
	}

	// Later heads serve the same inputs for earlier heights.
	for h, want := range served {
		var in metisrpc.ReplayInput
		if err := client.CallContext(t.Context(), &in, "metis_getReplayInput", hexutil.Uint64(h)); err != nil {
			t.Fatal(err)
		}
		if in.Head != want.Head || !bytes.Equal(*in.Record, *want.Record) || !bytes.Equal(in.Replay, want.Replay) ||
			in.WitnessHash != want.WitnessHash || in.Published.AnchorRoot != want.Published.AnchorRoot ||
			!bytes.Equal(in.PendingHistory, want.PendingHistory) {
			t.Fatalf("height %d replay input changed after later heights", h)
		}
		r, err := protocol.DecodeRecord(*in.Record)
		if err != nil {
			t.Fatal(err)
		}
		checkReplayParent(t, client, instance, in.Head, r.Header, in.Published.AnchorRoot)
	}

	for _, tc := range []struct {
		method string
		args   []any
		code   int
	}{
		{"metis_getReplayInput", []any{hexutil.Uint64(0)}, -32602},
		{"metis_getReplayInput", []any{hexutil.Uint64(last + 1)}, -32602},
		{"metis_getReplayWitness", []any{hexutil.Uint64(last + 1), hexutil.Uint64(0)}, -32602},
		{"metis_getReplayWitness", []any{hexutil.Uint64(1), served[1].WitnessParts}, -32602},
		{"metis_getReplayParent", []any{hexutil.Uint64(0)}, -32602},
		{"metis_getReplayParent", []any{hexutil.Uint64(last + 1)}, -32602},
	} {
		if err := client.CallContext(t.Context(), nil, tc.method, tc.args...); rpcCode(err) != tc.code {
			t.Fatalf("%s %v: %v", tc.method, tc.args, err)
		}
	}

	if err := n.PruneWitnesses(1, 2); err != nil {
		t.Fatal(err)
	}

	for _, call := range [][]any{{"metis_getReplayInput", hexutil.Uint64(2)}, {"metis_getReplayWitness", hexutil.Uint64(1), hexutil.Uint64(0)}} {
		if err := client.CallContext(t.Context(), nil, call[0].(string), call[1:]...); rpcCode(err) != -32001 {
			t.Fatalf("pruned %v: %v", call, err)
		}
	}

	if err := client.CallContext(t.Context(), new(metisrpc.ReplayInput), "metis_getReplayInput", hexutil.Uint64(3)); err != nil {
		t.Fatal(err)
	}

	// The network files take no height and need no Witness: they are served
	// unchanged after the pruning.
	var pruned metisrpc.ReplayConfig
	if err := client.CallContext(t.Context(), &pruned, "metis_getReplayConfig"); err != nil || !reflect.DeepEqual(pruned, gotConfig) {
		t.Fatal("replay config changed with the pruning", err)
	}

	// A server without the startup network files reports that explicitly.
	bare, err := metisrpc.NewServer(n.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bare.Stop)
	bareClient := rpc.DialInProc(bare)
	t.Cleanup(bareClient.Close)
	if err := bareClient.CallContext(t.Context(), nil, "metis_getReplayConfig"); err == nil {
		t.Fatal("replay config served without network files")
	}
}

// The header of a candidate rejected for its execution hash is served as the
// archive exported it, at that height only.
func TestReplayCandidateHeaderRPC(t *testing.T) {
	const last = 5
	n, archive := openIntervalArchive(t, "../spec/testvectors/source-history.tar.gz")
	pool, err := txpool.New(n.InstalledView, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	server, err := metisrpc.NewServer(n.InstalledView, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	client := rpc.DialInProc(server)
	t.Cleanup(client.Close)
	if err := n.ReplayDirectory(t.Context(), archive.Name(), last, nil); err != nil {
		t.Fatal(err)
	}
	rejected := false

	for h := uint64(1); h <= last; h++ {
		var in metisrpc.ReplayInput
		if err := client.CallContext(t.Context(), &in, "metis_getReplayInput", hexutil.Uint64(h)); err != nil {
			t.Fatalf("height %d: %v", h, err)
		}
		want := readArchiveFile(t, archive, itoa(h)+".candidate-header.rlp")
		var got []byte
		if in.CandidateHeader != nil {
			got = *in.CandidateHeader
		}
		if !bytes.Equal(got, want) || (in.CandidateHeader == nil) != (want == nil) {
			t.Fatalf("height %d candidate header differs from archive", h)
		}
		if (in.Requests != nil) != (in.Header != nil || in.CandidateHeader != nil) {
			t.Fatalf("height %d requests without a header, or a header without them", h)
		}
		rejected = rejected || want != nil
	}

	if !rejected {
		t.Fatal("archive has no rejected candidate")
	}
}
