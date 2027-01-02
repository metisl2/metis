package state

import (
	"bytes"
	"errors"
	"slices"

	"github.com/metisl2/metis/protocol"
)

// Sixteen pushes and sixteen pops visit at most 31 levels each. Even opening
// both children on every descent, plus FIFO, requests and all registered
// members, fits within this native-leaf budget.
const MaxFrontierLeaves = 4096

// Bound the encoded native leaf data, including the Hub request opening.
const MaxOpenedValueBytes = 2 + 4 + protocol.MaxKeyPublicBytes

// Frontier opens exactly the leaves read or replaced by a transition. Opaque
// subtrees retain their authenticated digest and cannot be traversed.
type Frontier struct {
	Leaves          []OpenedLeaf
	Bitmap, Helpers []byte
}
type OpenedLeaf struct {
	Path, Hash protocol.Hash
	Data       []byte
}
type accessSet map[protocol.Hash]struct{}

func (t *Tree) EndTrace() { t.access = nil; t.memberReads = nil }
func (t *Tree) Track()    { t.access = make(accessSet); t.memberReads = make(map[uint64]bool) }

// EnsureTracking starts a trace on a fresh production parent and preserves
// any reads already recorded during signed or stateless verification.
func (t *Tree) EnsureTracking() {
	if t.access == nil {
		t.Track()
	}
}

func (t *Tree) touch(path digest) {
	if t.access != nil {
		t.access[path] = struct{}{}
	}
	if t.allowed != nil {
		if _, ok := t.allowed[path]; !ok {
			t.fault = errors.New("missing native witness path")
		}
	}
}
func (t *Tree) Err() error { return t.fault }
func (t *Tree) frontier(paths accessSet) Frontier {
	keys := make([]digest, 0, len(paths))
	for p := range paths {
		keys = append(keys, p)
	}
	slices.SortFunc(keys, func(a, b digest) int { return bytes.Compare(a[:], b[:]) })
	f := Frontier{}
	var proof bitmap
	var walk func(*node, []digest, int)
	walk = func(n *node, paths []digest, level int) {
		if len(paths) == 0 {
			proof.add(n)
			return
		}
		if level == depth {
			entry := OpenedLeaf{Path: paths[0], Hash: t.digest(n, 0)}
			if n != nil {
				entry.Data = n.data
			}
			f.Leaves = append(f.Leaves, entry)
			return
		}
		split := 0
		for split < len(paths) && branch(paths[split], level) == 0 {
			split++
		}
		walk(child(n, 0), paths[:split], level+1)
		walk(child(n, 1), paths[split:], level+1)
	}
	walk(t.root, keys, 0)
	f.Bitmap, f.Helpers = proof.bits, proof.helpers
	return f
}

func OpenFrontier(network protocol.NetworkInstanceID, root ConsensusStateRoot, f Frontier) (Tree, error) {
	t := New(network)
	if len(f.Leaves) > MaxFrontierLeaves {
		return *t, errors.New("native frontier exceeds leaf budget")
	}
	t.allowed = make(accessSet, len(f.Leaves))
	for i, l := range f.Leaves {
		if len(l.Data) > MaxOpenedValueBytes {
			return *t, errors.New("native frontier exceeds preimage budget")
		}
		if i > 0 && bytes.Compare(f.Leaves[i-1].Path[:], l.Path[:]) >= 0 {
			return *t, errors.New("unordered native witness leaves")
		}
		t.allowed[l.Path] = struct{}{}
	}
	reader := frontierReader{Tree: t, bitmap: f.Bitmap, helpers: f.Helpers}
	var err error
	t.root, err = reader.walk(f.Leaves, 0)
	if err != nil {
		return *t, err
	}
	count := reader.count
	if len(reader.helpers) != 0 || len(f.Bitmap) != (count+7)/8 || count%8 != 0 && f.Bitmap[count/8]>>uint(count%8) != 0 || t.Root() != root {
		return *t, errors.New("invalid native frontier")
	}
	return *t, nil
}

type frontierReader struct {
	*Tree
	bitmap, helpers []byte
	count           int
}

func (r *frontierReader) sibling(level int) (*node, error) {
	pos := r.count
	r.count++
	if pos/8 >= len(r.bitmap) {
		return nil, errors.New("missing frontier bitmap")
	}
	if r.bitmap[pos/8]&(1<<(pos%8)) == 0 {
		return nil, nil
	}
	if len(r.helpers) < digestBytes {
		return nil, errors.New("missing frontier sibling")
	}
	h := digest(r.helpers[:digestBytes])
	r.helpers = r.helpers[digestBytes:]
	if h == r.empty[depth-level] {
		return nil, errors.New("redundant default sibling")
	}
	return &node{hash: h}, nil
}
func (r *frontierReader) walk(leaves []OpenedLeaf, level int) (*node, error) {
	if len(leaves) == 0 {
		return r.sibling(level)
	}
	if level == depth {
		l := leaves[0]
		if l.Hash == r.empty[0] {
			if len(l.Data) != 0 {
				return nil, errors.New("preimage for absent leaf")
			}
			return nil, nil
		}
		return &node{hash: l.Hash, data: l.Data}, nil
	}
	split := 0
	for split < len(leaves) && branch(leaves[split].Path, level) == 0 {
		split++
	}
	l, err := r.walk(leaves[:split], level+1)
	if err != nil {
		return nil, err
	}
	rightNode, err := r.walk(leaves[split:], level+1)
	if err != nil {
		return nil, err
	}
	if l == nil && rightNode == nil {
		return nil, nil
	}
	left, right := r.digest(l, depth-level-1), r.digest(rightNode, depth-level-1)
	return &node{children: [2]*node{l, rightNode}, hash: hash(nodeDomain, left[:], right[:])}, nil
}

// OpenTyped opens the typed leaf (namespace, key), present or not, against the
// tree's root and nothing else.
func (t *Tree) OpenTyped(namespace uint16, key []byte) Frontier {
	return t.frontier(accessSet{TypedPath(t.network, namespace, key): {}})
}

// TypedLeaf is the leaf hash PutTypedValue installs at path.
func TypedLeaf(path protocol.Hash, namespace uint16, valueRoot protocol.Hash) protocol.Hash {
	return hash(leafDomain, path[:], le16(namespace), le16(1), valueRoot[:])
}

// TypedKey names a typed leaf.
type TypedKey struct {
	Namespace uint16
	Key       []byte
}

// SnapshotProof adds the paths necessary to authenticate the bounded member
// table and configuration, and opens the typed leaves asked for. Dynamic
// ledger access comes from the actual replay.
func (s BidState) SnapshotProof(next *BidState, typed ...TypedKey) (Frontier, error) {
	s.Tree.Track()
	if err := s.RestoreCommitments(); err != nil {
		return Frontier{}, err
	}
	for _, k := range typed {
		s.Tree.access[TypedPath(s.Tree.network, k.Namespace, k.Key)] = struct{}{}
	}

	if next != nil {
		for p := range next.Tree.access {
			s.Tree.access[p] = struct{}{}
		}
	}
	if len(s.Tree.access) > MaxFrontierLeaves {
		return Frontier{}, errors.New("native transition exceeds leaf budget")
	}
	return s.Tree.frontier(s.Tree.access), nil
}

// WitnessParent selects the registered set and the historical records read
// during the candidate, including reads made by a discarded NORMAL trial.
func (s BidState) WitnessParent(next *BidState) (BidState, error) {
	rows := make(map[uint64]Member, len(s.Registered))
	for _, i := range s.Registered {
		rows[i] = s.Members[i]
	}
	if next != nil {
		for i := range next.Tree.memberReads {
			if !s.HasMemberIndex(i) {
				continue
			}
			m, ok, err := s.MemberAt(i)
			if err != nil || !ok {
				return BidState{}, errors.New("missing accessed member")
			}
			rows[i] = m
		}
	}
	s.Members = rows
	return s, nil
}

// VerifyOpenings checks the authenticated parent after replay. Restoring the
// role table reconstructs its preimages, so the supplied copies must agree.
// Dynamic ledger reads independently authenticate their SSZ preimages.
func (t Tree) VerifyOpenings(proof Frontier) error {
	if t.Err() != nil {
		return t.Err()
	}
	if len(t.access) != len(proof.Leaves) {
		return errors.New("native witness path set mismatch")
	}
	for _, leaf := range proof.Leaves {
		if _, ok := t.access[leaf.Path]; !ok {
			return errors.New("unused native witness path")
		}
		if n := t.leafAt(leaf.Path); n != nil && !bytes.Equal(leaf.Data, n.data) {
			return errors.New("noncanonical native witness preimage")
		}
	}
	return nil
}
