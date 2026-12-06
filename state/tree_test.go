package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/holiman/uint256"

	"github.com/metisl2/metis/protocol"
)

type proofSet struct {
	Singles []string `json:"singles"`
	Batch   string   `json:"batch"`
}
type vectors struct {
	ReadOnlyBatch string
	WrongRoots    map[string]string

	Network, EmptyRoot, SingleLeafRoot, ZeroLeafRoot, OldRoot, NewRoot string
	Keys                                                               []struct {
		Kind                   Kind
		Index                  uint64
		Address, Identity, Key string
	}
	Initial [][3]uint64
	Records []struct{ Value, ValueRoot, Leaf string }
	Ops     []struct {
		Key    int
		Action Action
		Amount string
	}
	proofSet
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func unhex(t testing.TB, s string) []byte {
	t.Helper()
	v, err := hex.DecodeString(s)
	must(t, err)
	return v
}
func equalHex(t *testing.T, got []byte, want string) {
	t.Helper()
	if hex.EncodeToString(got) != want {
		t.Fatalf("got %x, want %s", got, want)
	}
}
func (v vectors) key(t testing.TB, i int) RewardKey {
	k := v.Keys[i]
	return RewardKey{k.Kind, k.Index, Address(unhex(t, k.Address))}
}
func TestRewardProofs(t *testing.T) {
	data, err := os.ReadFile("../spec/testvectors/reward_state.json")
	must(t, err)
	var v vectors
	must(t, json.Unmarshal(data, &v))
	network := protocol.NetworkInstanceID(unhex(t, v.Network))
	tree, serial := New(network), New(network)
	checkRoot := func(tree *Tree, want string) { t.Helper(); root := tree.Root(); equalHex(t, root[:], want) }
	checkRoot(tree, v.EmptyRoot)
	if len(v.Records) != len(v.Initial) || len(v.Singles) != len(v.Keys) {
		t.Fatal("reward vector lacks a record or proof for its input")
	}
	for i, k := range v.Keys {
		key := v.key(t, i)
		path, err := key.Path(network)
		must(t, err)
		equalHex(t, path[:], k.Key)
		if path != hash(keyDomain, network[:], le16(uint16(k.Kind)), unhex(t, k.Identity)) {
			t.Fatalf("identity preimage differs for key %d", i)
		}
	}
	for i, row := range v.Initial {
		key := v.key(t, int(row[0]))
		path, err := key.Path(network)
		must(t, err)
		reward := Reward{*uint256.NewInt(row[1]), *uint256.NewInt(row[2])}
		encoded := reward.bytes()
		equalHex(t, encoded, v.Records[i].Value)
		root := sha256.Sum256(encoded)
		equalHex(t, root[:], v.Records[i].ValueRoot)
		h := leaf(path, key.Kind, reward)
		equalHex(t, h[:], v.Records[i].Leaf)
		must(t, tree.Put(key, reward))
		must(t, serial.Put(key, reward))
		if i == 0 {
			checkRoot(tree, v.SingleLeafRoot)
		}
		if reward == (Reward{}) {
			z := New(network)
			must(t, z.Put(key, reward))
			checkRoot(z, v.ZeroLeafRoot)
			must(t, z.Apply([]Operation{{Key: key, Action: Delete}}))
			checkRoot(z, v.EmptyRoot)
		}
	}
	checkRoot(tree, v.OldRoot)
	var exported proofSet
	for i := range v.Keys {
		k := v.key(t, i)
		p, err := tree.Single(k)
		must(t, err)
		equalHex(t, p, v.Singles[i])
		value, err := VerifySingle(network, tree.Root(), k, p)
		must(t, err)
		got, present, err := tree.Get(k)
		must(t, err)
		if (value != nil) != present || present && *value != got {
			t.Fatal("verified record differs from stored record")
		}
		exported.Singles = append(exported.Singles, hex.EncodeToString(p))
	}
	for name, invalid := range v.WrongRoots {
		if _, err := VerifySingle(network, ConsensusStateRoot(unhex(t, invalid)), v.key(t, 0), unhex(t, v.Singles[0])); err == nil || err.Error() != "invalid proof or root" {
			t.Fatalf("%s: got %v, want root mismatch", name, err)
		}
	}
	readOnly, err := tree.Batch([]Operation{{Key: v.key(t, 0), Action: Read}})
	must(t, err)
	equalHex(t, readOnly, v.ReadOnlyBatch)
	var ops []Operation
	for _, o := range v.Ops {
		amt, err := uint256.FromDecimal(o.Amount)
		must(t, err)
		ops = append(ops, Operation{v.key(t, o.Key), o.Action, *amt})
	}
	proof, err := tree.Batch(ops)
	must(t, err)
	equalHex(t, proof, v.Batch)
	exported.Batch = hex.EncodeToString(proof)
	wrong := slices.Clone(ops)
	wrong[3], wrong[4] = wrong[4], wrong[3]
	if err := tree.Apply(wrong); err == nil || err.Error() != "insufficient available reward" {
		t.Fatalf("reservation before credit: %v", err)
	}
	checkRoot(tree, v.OldRoot)
	must(t, tree.Apply(ops))
	checkRoot(tree, v.NewRoot)
	for _, o := range ops {
		must(t, serial.Apply([]Operation{o}))
	}
	checkRoot(serial, v.NewRoot)
	if path, ok := os.LookupEnv("METIS_REWARD_PROOFS"); ok {
		output, err := json.Marshal(exported)
		must(t, err)
		must(t, os.WriteFile(path, output, 0600))
	}
}

func TestRejectSingle(t *testing.T) {
	network := protocol.NetworkInstanceID{1}
	tree := New(network)
	key := RewardKey{Kind: ValidatorBidClaimable}
	must(t, tree.Put(key, Reward{Total: *uint256.NewInt(1)}))
	proof, err := tree.Single(key)
	must(t, err)
	other := New(network)
	must(t, other.Put(RewardKey{Kind: SequencerRewardClaimable, Index: 1}, Reward{}))
	badBitmap := bytes.Clone(proof)
	badBitmap[65] = 1
	redundant := append(bytes.Clone(badBitmap), tree.empty[0][:]...)
	badValue := bytes.Clone(proof)
	badValue[33] = 2
	for _, tc := range []struct {
		name, want string
		network    protocol.NetworkInstanceID
		root       ConsensusStateRoot
		key        RewardKey
		proof      []byte
	}{
		{"wrong root", "invalid proof or root", network, other.Root(), key, proof}, {"wrong network", "invalid proof or root", protocol.NetworkInstanceID{2}, tree.Root(), key, proof},
		{"wrong kind", "invalid proof or root", network, tree.Root(), RewardKey{Kind: SequencerRewardClaimable, Index: 1}, proof},
		{"missing sibling", "missing sibling", network, tree.Root(), key, badBitmap}, {"explicit empty", "redundant default sibling", network, tree.Root(), key, redundant},
		{"invalid reserved", "reserved exceeds total", network, tree.Root(), key, badValue}, {"trailing", "invalid proof or root", network, tree.Root(), key, append(bytes.Clone(proof), 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := VerifySingle(tc.network, tc.root, tc.key, tc.proof); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRewardBoundaries(t *testing.T) {
	tree := New(protocol.NetworkInstanceID{})
	k := RewardKey{Kind: ValidatorBidClaimable}
	var max uint256.Int
	max.SetAllOne()
	must(t, tree.Put(k, Reward{Total: max}))
	root := tree.Root()
	for _, tc := range []struct {
		op   Operation
		want string
	}{
		{Operation{k, Credit, *uint256.NewInt(1)}, "reward total overflow"},
		{Operation{k, Pay, *uint256.NewInt(1)}, "insufficient reservation"},
		{Operation{Key: k, Action: Reserve}, "zero reservation"},
		{Operation{Key: k, Action: Delete}, "outstanding reward cannot be deleted"},
	} {
		if err := tree.Apply([]Operation{tc.op}); err == nil || err.Error() != tc.want || tree.Root() != root {
			t.Fatalf("%s: got %v; want %q and unchanged root", tc.op.Action, err, tc.want)
		}
	}
	must(t, tree.Apply([]Operation{{k, Reserve, max}}))
	reservedRoot := tree.Root()
	if err := tree.Apply([]Operation{{Key: k, Action: Pay}}); err == nil || err.Error() != "insufficient reservation" || tree.Root() != reservedRoot {
		t.Fatalf("zero payment with funds reserved: %v", err)
	}
	must(t, tree.Apply([]Operation{{k, Pay, max}}))
	v, present, err := tree.Get(k)
	must(t, err)
	if !present || v != (Reward{}) {
		t.Fatal("expected present zero reward")
	}
	if tree.Put(k, Reward{Reserved: max}) == nil {
		t.Fatal("accepted invalid initial record")
	}
	for _, key := range []RewardKey{{Kind: SequencerRewardClaimable}, {Kind: ValidatorBidClaimable, Index: 1}, {Kind: 3}} {
		if tree.Apply([]Operation{{Key: key, Action: Read}}) == nil {
			t.Fatal("accepted invalid key")
		}
	}
}

// Compare whole-batch commits with sequential settlement over repeated keys.
// Native fuzzing persists a failing sequence as a reproducible corpus input.
func FuzzBatchSettlement(f *testing.F) {
	f.Add([]byte{1, 6, 11, 4, 0})
	f.Add([]byte{1, 21, 41, 2, 7, 17, 12})
	f.Fuzz(func(t *testing.T, input []byte) {
		if len(input) == 0 || len(input) > 64 {
			return
		}
		network := protocol.NetworkInstanceID{}
		batch, serial := New(network), New(network)
		ops := make([]Operation, 0, len(input))
		for _, code := range input {
			key := RewardKey{Kind: ValidatorBidClaimable, Beneficiary: Address{(code / 5) % 4}}
			op := Operation{Key: key, Action: [...]Action{Read, Credit, Reserve, Pay, Delete}[code%5]}
			if op.Action != Read && op.Action != Delete {
				op.Amount.SetUint64(uint64(code/20) + 1)
			}
			ops = append(ops, op)
		}
		parent := batch.Root()
		accepted := true
		for _, op := range ops {
			if err := serial.Apply([]Operation{op}); err != nil {
				accepted = false
				break
			}
		}
		err := batch.Apply(ops)
		if (err == nil) != accepted {
			t.Fatalf("batch/serial acceptance differs: %v", err)
		}
		want := parent
		if accepted {
			want = serial.Root()
		}
		if batch.Root() != want {
			t.Fatalf("got %x, want %x", batch.Root(), want)
		}
	})
}

func TestCandidatePreservesParent(t *testing.T) {
	network := protocol.NetworkInstanceID{1}
	parent := New(network)
	key := RewardKey{Kind: ValidatorBidClaimable}
	original := Reward{Total: *uint256.NewInt(12)}
	must(t, parent.Put(key, original))
	oldRoot := parent.Root()
	proof, err := parent.Single(key)
	must(t, err)
	for _, action := range []string{"put", "apply"} {
		t.Run(action, func(t *testing.T) {
			candidate := *parent
			switch action {
			case "put":
				must(t, candidate.Put(key, Reward{}))
			case "apply":
				must(t, candidate.Apply([]Operation{{key, Reserve, *uint256.NewInt(5)}}))
			}
			if candidate.Root() == oldRoot || parent.Root() != oldRoot {
				t.Fatal("candidate and parent roots are not isolated")
			}
			got, present, err := parent.Get(key)
			must(t, err)
			if !present || got != original {
				t.Fatal("parent record changed")
			}
			_, err = VerifySingle(network, parent.Root(), key, proof)
			must(t, err)
		})
	}
}

func TestFrontierRewardProofs(t *testing.T) {
	network := protocol.NetworkInstanceID{1}
	full := New(network)
	key := RewardKey{Kind: ValidatorBidClaimable}
	must(t, full.Put(key, Reward{Total: *uint256.NewInt(9)}))
	p, err := key.Path(network)
	must(t, err)
	partial, err := OpenFrontier(network, full.Root(), full.frontier(accessSet{p: {}}))
	must(t, err)
	got, err := partial.Single(key)
	must(t, err)
	v, err := VerifySingle(network, full.Root(), key, got)
	must(t, err)
	if v == nil || v.Total.Uint64() != 9 {
		t.Fatal("opened reward differs from the committed amount")
	}
	ops := []Operation{{Key: key, Action: Read}}
	got, err = partial.Batch(ops)
	must(t, err)
	want, err := full.Batch(ops)
	must(t, err)
	if !bytes.Equal(got, want) {
		t.Fatal("partial and full trees produced different reward batch proofs")
	}
	other := RewardKey{Kind: SequencerRewardClaimable, Index: 1}
	if _, err := partial.Single(other); err == nil {
		t.Fatal("produced a proof for an unopened path")
	}
}

func TestFrontierCanonicalBounds(t *testing.T) {
	full := New(protocol.NetworkInstanceID{1})
	// Two paths diverging at the final bit give 255 opaque sibling bits.
	var left, right digest
	right[31] = 1
	parent := full.Root()
	proof := func() Frontier { return full.frontier(accessSet{left: {}, right: {}}) }
	if _, err := OpenFrontier(full.network, parent, proof()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		change     func(*Frontier)
	}{
		{"duplicate", "unordered native witness leaves", func(f *Frontier) { f.Leaves[1] = f.Leaves[0] }},
		{"unsorted", "unordered native witness leaves", func(f *Frontier) { f.Leaves[0], f.Leaves[1] = f.Leaves[1], f.Leaves[0] }},
		{"tail bit", "invalid native frontier", func(f *Frontier) { f.Bitmap[len(f.Bitmap)-1] |= 0x80 }},
		{"unused helper", "invalid native frontier", func(f *Frontier) { f.Helpers = append(f.Helpers, make([]byte, 32)...) }},
		{"leaf budget", "native frontier exceeds leaf budget", func(f *Frontier) { f.Leaves = make([]OpenedLeaf, 4097) }},
		{"preimage budget", "native frontier exceeds preimage budget", func(f *Frontier) { f.Leaves[0].Data = make([]byte, MaxOpenedValueBytes+1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := proof()
			tc.change(&f)
			if _, err := OpenFrontier(full.network, parent, f); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v want %s", err, tc.want)
			}
		})
	}
}

// Benchmark the native producer on the same input as the Rust and Guest verifiers.
func BenchmarkRewardWitnessAndUpdate(b *testing.B) {
	data, err := os.ReadFile("../spec/testvectors/reward_state.json")
	must(b, err)
	var v vectors
	must(b, json.Unmarshal(data, &v))
	parent := New(protocol.NetworkInstanceID(unhex(b, v.Network)))
	for _, row := range v.Initial {
		must(b, parent.Put(v.key(b, int(row[0])), Reward{*uint256.NewInt(row[1]), *uint256.NewInt(row[2])}))
	}
	var ops []Operation
	for _, o := range v.Ops {
		amount, err := uint256.FromDecimal(o.Amount)
		must(b, err)
		ops = append(ops, Operation{v.key(b, o.Key), o.Action, *amount})
	}
	wantRoot := ConsensusStateRoot(unhex(b, v.NewRoot))
	wantWitness := unhex(b, v.Batch)
	for b.Loop() {
		tree := *parent
		w, err := tree.Batch(ops)
		if err != nil {
			b.Fatal(err)
		}
		if err := tree.Apply(ops); err != nil {
			b.Fatal(err)
		}
		if tree.Root() != wantRoot || !bytes.Equal(w, wantWitness) {
			b.Fatal("reward root or witness differs from vector")
		}
	}
	b.ReportMetric(float64(len(wantWitness)), "witness-B/op")
}
