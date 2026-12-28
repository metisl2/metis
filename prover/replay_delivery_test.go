package prover

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/jsonfile"
	"github.com/metisl2/metis/internal/testarchive"
	"github.com/metisl2/metis/internal/testda"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/l1source/checkpoint"
	"github.com/metisl2/metis/protocol"
)

// Keep the deployed development journal distinct from the native task
// exercise. The development verifier has no child programs or proving keys.
type deliveryIndex struct {
	Archive, Range                           string
	AcceptedID                               common.Hash
	AcceptedPublicValues, NativePublicValues hexutil.Bytes
	Batches                                  []deliveryBatch
	History                                  hexutil.Bytes
	Children                                 []deliveryTask
	Aggregate                                deliveryTask
}

type deliveryTask struct {
	Kind          TaskKind
	Route, Inputs hexutil.Bytes
	ID            common.Hash
}

type deliveryBatch struct {
	ID, Mask                               common.Hash
	Manifest, State, Availability, Journal hexutil.Bytes
	FirstBlob, L, Q, R                     int
	Steps                                  []deliveryStep
}

type deliveryStep struct {
	Height                uint64
	SSZBytes, NativeBytes int
	BlockID, RecordHash   common.Hash
	AuthRoots             []common.Hash
	Replay, Auth          common.Hash
}

func TestReplayProofInputs(t *testing.T) {
	for _, tc := range []struct {
		archive, name string
		counts        []int
	}{
		{"maximum-recovery-history.tar.gz", "maximum", []int{1}},
		{"history.tar.gz", "capacity", []int{133, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			testarchive.Extract(t, filepath.Join("../spec/testvectors/settlement-capacity", tc.archive), dir)
			idx := deliveryIndex{Archive: tc.archive, Range: tc.name}
			idx.rebuild(t, dir, tc.counts)
			raw, err := json.MarshalIndent(idx, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, '\n')
			name := "proof-inputs-" + tc.name + ".json"
			if dest := os.Getenv("METIS_REPLAY_PROOF_INPUTS"); dest != "" {
				if err := os.WriteFile(filepath.Join(dest, name), raw, 0600); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(filepath.Join("../spec/testvectors/da", name))
			if err != nil || !bytes.Equal(raw, want) {
				t.Fatal("delivery index differs", name, err)
			}
		})
	}
}

func deliverySSZ[T any](t *testing.T, value *T) hexutil.Bytes {
	t.Helper()
	raw, err := protocol.MarshalSSZ(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (idx *deliveryIndex) rebuild(t *testing.T, dir string, counts []int) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	file := func(suffix string) string { return filepath.Join(dir, idx.Range+"."+suffix) }
	in, err := jsonfile.Read[struct {
		Prepared                 []da.Prepared
		PublishedOpenings        []genesis.PublishedOpening
		Facts                    []HistoryFact
		Post                     protocol.Head
		ParentOutbox, PostOutbox protocol.OutboxCheckpoint
	}](file("inputs.json"))
	check(err)
	accepted, err := jsonfile.Read[struct {
		AcceptedID, Checkpoint   common.Hash
		Batches                  []common.Hash
		HistoryCheckpoint        checkpoint.Registration
		RegisteredHistoryVersion protocol.HistoryVersion
		PublicValues             hexutil.Bytes
	}](file("accepted.json"))
	check(err)
	deployment, err := jsonfile.Read[struct {
		Network, Instance, GenesisHash, HistoryInstance common.Hash
		Registry                                        common.Address
	}](filepath.Join(dir, "history-route.json"))
	check(err)
	if len(in.PublishedOpenings) != len(counts) || len(in.Prepared) != len(counts) || len(accepted.Batches) != len(counts) || len(accepted.PublicValues) != 896 ||
		in.ParentOutbox.Present || in.PostOutbox.Present || len(in.Facts) != 1 {
		t.Fatal("unexpected archive scope")
	}
	idx.AcceptedID = accepted.AcceptedID
	idx.AcceptedPublicValues = accepted.PublicValues
	cfg := proofFixture(t)
	prefix := cfg.Prefixes[0].ScheduleCommitment
	approval := ApprovedProgram{ProofConfig: cfg.ProofConfig, Enabled: true, Children: map[TaskKind]ProgramRoute{},
		Aggregation: ProgramRoute{cfg.SettlementProgram.AggregationProgramID, cfg.SettlementProgram.VerificationKeyCommitment, cfg.SettlementProgram.BackendJournalSchema}}
	for _, kind := range []TaskKind{State, DataAvailability, PublicSignatureRange, History} {
		repeat := func(n byte) common.Hash { return common.Hash(bytes.Repeat([]byte{n}, 32)) }
		approval.Children[kind] = ProgramRoute{repeat(byte(kind)), repeat(10 + byte(kind)), repeat(20 + byte(kind))}
	}
	config := cfg.Prefixes[0].ProofConfigHash
	route := SettlementRoute{Network: deployment.Network, Settlement: deployment.Instance, HistoryInstance: deployment.HistoryInstance, Registry: deployment.Registry,
		Rules: checkpoint.ApprovedRules(l1source.Authority{Genesis: deployment.GenesisHash, Preset: l1source.Minimal}), Programs: map[common.Hash]ApprovedProgram{config: approval}}
	witness := HistoryWitness{deployment.Registry, accepted.HistoryCheckpoint}
	idx.NativePublicValues = bytes.Clone(accepted.PublicValues)
	copy(idx.NativePublicValues[64:96], config[:])
	journal := idx.NativePublicValues
	facts, err := HistoryFactsDigest(route.Network, route.Rules.Genesis, in.Facts)
	check(err)
	aggregate := Task{Kind: SettlementAggregation, Route: approval.Aggregation}
	var children []Task
	var batches []SettlementBatch
	task := func(child Task) deliveryTask {
		id, err := child.ID(v1Schedule)
		check(err)
		return deliveryTask{child.Kind, deliverySSZ(t, &child.Route), deliverySSZ(t, &child.Inputs), id}
	}
	add := func(kind TaskKind, scope Inputs, statement common.Hash) {
		scope.Statement = statement
		child := Task{Kind: kind, Route: approval.Children[kind], Inputs: scope}
		children = append(children, child)
		idx.Children = append(idx.Children, task(child))
		aggregate.Inputs.Dependencies = append(aggregate.Inputs.Dependencies, dependency(t, v1Schedule, child))
	}
	first, last := in.Prepared[0].Manifest, in.Prepared[len(counts)-1].Manifest
	anchor := crypto.Keccak256Hash(journal[256:576])
	aggregate.Inputs = Inputs{Network: route.Network, Settlement: route.Settlement, ProtocolVersion: 1, StartHeight: first.StartHeight, EndHeight: last.EndHeight, ParentBlockID: first.ParentBlockID, LastBlockID: last.LastBlockID, ParentAnchor: anchor, BatchRef: common.Hash(journal[128:160]), HistoryCheckpoint: accepted.Checkpoint}
	aggregate.Inputs.Statement, err = Settlement(config, prefix, journal)
	check(err)
	f, err := os.Open(file("blobs"))
	check(err)
	defer func() { check(f.Close()) }()
	var maximum proofHistory
	if idx.Range == "maximum" {
		maximum = readProofHistory(t, file("json"))
	}
	position := 0
	published := testda.GenesisPublished(t, filepath.Join(dir, "source"))
	for i, p := range in.Prepared {
		check(in.PublishedOpenings[i].Verify(deployment.Network, p.Parent.ConsensusRoot))
		if in.PublishedOpenings[i].ParentPublishedAnchorRoot != published {
			t.Fatal("wrong parent Published", i)
		}
		m := p.Manifest
		id, err := m.ID()
		check(err)
		if p.ID != id || id != accepted.Batches[i] || m.BlobCount() != counts[i] {
			t.Fatal("wrong batch", i)
		}
		blobs := make([]kzg4844.Blob, m.BlobCount())
		for j := range blobs {
			_, err = io.ReadFull(f, blobs[j][:])
			check(err)
		}
		rows, err := da.RecoverIndexedBatch(m, blobs, p.BlobVersionedHashes, v1Schedule, published)
		check(err)
		stream, err := da.Unpack(blobs, int(m.EncodedLength))
		check(err)
		mask, ok := m.PublicationMask()
		if !ok {
			t.Fatal("full mask")
		}
		abi, err := m.ABIEncode()
		check(err)
		entry := deliveryBatch{ID: id, Mask: mask, Manifest: abi, FirstBlob: position, L: len(stream)}
		position += len(blobs)
		le := binary.LittleEndian
		n := le.Uint32(stream)
		entry.Q, entry.R = len(stream)-int(n), len(stream)-int(n)
		for s := stream[4 : 4+n]; len(s) > 0; s = s[22+le.Uint64(s[14:]):] {
			entry.Q += int(le.Uint64(s[6:]))
		}
		state := StateStatement{AccumulatorIn: protocol.InitialAuthListCommitment(route.Network, 1, m.StartHeight, m.EndHeight, m.ParentBlockID),
			ReplayIn: m.InitialReplayCommitment(), Records: m.ReplayCommitment, Requests: types.CalcRequestsHash(nil), Schedule: prefix, Authentication: facts}
		state.AccumulatorOut, state.ReplayOut = state.AccumulatorIn, state.ReplayIn
		for j := range rows {
			r := &rows[j]
			h := r.Header().Height
			var signed []byte
			if idx.Range == "maximum" {
				signed = maximum.Steps[h-1].Record
			} else {
				signed, err = os.ReadFile(filepath.Join(dir, "history", fmt.Sprintf("%d.ssz", h)))
				check(err)
			}
			raw, err := r.MarshalSSZ()
			check(err)
			record, err := protocol.DecodeRecord(signed)
			check(err)
			public, err := record.PublicReplay()
			check(err)
			projection, err := public.MarshalSSZ()
			check(err)
			native := signed[16:le.Uint32(signed[4:])]
			if !bytes.Equal(raw, projection) || idx.Range == "maximum" && (len(signed) != 1059946 || len(native) != 1049380 || len(raw) != 804) {
				t.Fatal("signed projection", h)
			}
			entry.R += 4 + max(len(raw), len(native))
			hash, err := protocol.HashPublicRecord(h, raw)
			check(err)
			roots, err := r.AuthRoots()
			check(err)
			state.AccumulatorOut, err = r.AppendAuthHeight(state.AccumulatorOut)
			check(err)
			state.ReplayOut = hashWords("METIS_REPLAY_STEP_V1", state.ReplayOut, common.Hash(hash))
			root, err := protocol.HashTreeRoot(new(r.Header()))
			check(err)
			block := common.Hash(protocol.DeriveBlockID(protocol.HeaderRoot(root)))
			entry.Steps = append(entry.Steps, deliveryStep{h, len(raw), len(native), block, common.Hash(hash), roots, state.ReplayOut, state.AccumulatorOut})
		}
		post := in.Post
		if i+1 < len(in.Prepared) {
			post = in.Prepared[i+1].Parent
		}
		if post.BlockID != m.LastBlockID || post.H != m.EndHeight {
			t.Fatal("wrong post-anchor")
		}
		state.PostAnchor = crypto.Keccak256Hash(uintWord(post.H).Bytes(), post.BlockID[:], post.ConsensusRoot[:], uintWord(post.E).Bytes(), post.ExecutionHash[:], post.ExecutionRoot[:], make([]byte, 128))
		batches = append(batches, SettlementBatch{m, state, in.Facts})
		scope := Inputs{Network: route.Network, Settlement: route.Settlement, ProtocolVersion: 1, StartHeight: m.StartHeight, EndHeight: m.EndHeight, ParentBlockID: m.ParentBlockID, LastBlockID: m.LastBlockID, ParentAnchor: anchor, BatchRef: id, HistoryCheckpoint: accepted.Checkpoint}
		stateID, err := state.Commitment()
		check(err)
		add(State, scope, stateID)
		scope.ParentAnchor = common.Hash{}
		availability, err := Availability(m)
		check(err)
		daID, err := availability.Commitment()
		check(err)
		add(DataAvailability, scope, daID)
		sig := protocol.SignaturePublicValues{NetworkInstanceID: route.Network, ProtocolVersion: 1, SignatureProofVersion: 1, StartHeight: m.StartHeight, EndHeight: m.EndHeight, ParentBlockID: m.ParentBlockID, LastBlockID: m.LastBlockID, AuthListCommitment: state.AccumulatorOut}
		add(PublicSignatureRange, scope, sig.ContextID())
		entry.State, entry.Availability, entry.Journal = deliverySSZ(t, &state), deliverySSZ(t, &availability), sig.Bytes()
		idx.Batches = append(idx.Batches, entry)
		anchor = state.PostAnchor
	}
	if _, err = f.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatal("trailing blobs", err)
	}
	history := HistoryStatement{accepted.RegisteredHistoryVersion, route.Rules.Genesis, route.HistoryInstance, accepted.Checkpoint, facts}
	idx.History = deliverySSZ(t, &history)
	historyID, err := history.Commitment()
	check(err)
	shared := aggregate.Inputs
	shared.Dependencies = nil
	add(History, shared, historyID)
	idx.Aggregate = task(aggregate)
	check(aggregate.CheckSettlement(route, accepted.RegisteredHistoryVersion, v1Schedule, batches, journal, children, witness))
	check(idx.checkJournals(accepted.Batches))
	// Keep the settlement statement current when changing the expected
	// post-state. The verified State child still opens the original anchor.
	changed := bytes.Clone(journal)
	changed[20*common.HashLength] ^= 1
	altered := aggregate
	altered.Inputs.Statement, err = Settlement(config, prefix, changed)
	check(err)
	if err := altered.CheckSettlement(route, accepted.RegisteredHistoryVersion, v1Schedule, batches, changed, children, witness); err == nil || err.Error() != "settlement post-anchor differs from final State proof" {
		t.Fatal("wrong final state accepted or rejected at wrong boundary", err)
	}
	if err := aggregate.CheckSettlement(route, accepted.RegisteredHistoryVersion, v1Schedule, batches, journal[:len(journal)-1], children, witness); err == nil {
		t.Fatal("truncated public values")
	}
	if len(counts) > 1 {
		bad := *idx
		bad.Batches = idx.Batches[:1]
		if bad.checkJournals(accepted.Batches) == nil {
			t.Fatal("missing journal")
		}
		bad.Batches = slices.Clone(idx.Batches)
		bad.Batches[1] = bad.Batches[0]
		if bad.checkJournals(accepted.Batches) == nil {
			t.Fatal("duplicate journal")
		}
		bad.Batches = []deliveryBatch{idx.Batches[1], idx.Batches[0]}
		if bad.checkJournals(accepted.Batches) == nil {
			t.Fatal("out of order")
		}
		// Also keep the list of physical identities intact and replace only
		// the independently supplied signature journals.
		bad.Batches = slices.Clone(idx.Batches)
		bad.Batches[1].Journal = nil
		if bad.checkJournals(accepted.Batches) == nil {
			t.Fatal("absent signature journal")
		}
		bad.Batches[1].Journal = idx.Batches[0].Journal
		if bad.checkJournals(accepted.Batches) == nil {
			t.Fatal("reused signature journal")
		}
		bad.Batches[0].Journal = idx.Batches[1].Journal
		if bad.checkJournals(accepted.Batches) == nil {
			t.Fatal("swapped signature journals")
		}
	}
}

func (idx deliveryIndex) checkJournals(ids []common.Hash) error {
	if len(ids) != len(idx.Batches) || len(idx.Children) != 3*len(ids)+1 {
		return fmt.Errorf("incomplete delivery")
	}
	seen := make(map[common.Hash]bool)
	for i, b := range idx.Batches {
		m, err := da.DecodeManifest(b.Manifest)
		if err != nil {
			return err
		}
		id, err := m.ID()
		if err != nil || id != ids[i] || id != b.ID || seen[id] {
			return fmt.Errorf("unexpected member %d", i)
		}
		seen[id] = true
		s, err := protocol.ParseSignaturePublicValues(b.Journal)
		if err != nil || s.NetworkInstanceID != m.NetworkInstanceID || s.StartHeight != m.StartHeight || s.EndHeight != m.EndHeight || s.ParentBlockID != m.ParentBlockID || s.LastBlockID != m.LastBlockID || s.AuthListCommitment != m.AuthListCommitment {
			return fmt.Errorf("wrong journal %d", i)
		}
	}
	return nil
}
