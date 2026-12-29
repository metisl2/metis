package state

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/metisl2/metis/protocol"
)

const (
	depth              = 256
	siblingBitmapBytes = depth / 8
	digestBytes        = len(digest{})
)

type node struct {
	children [2]*node
	hash     digest
	data     []byte

	namespace uint16
}

// Tree holds one development state root. Copy a constructed Tree to fork
// its state; subsequent writes share only immutable nodes with the parent.
type Tree struct {
	access, allowed accessSet
	memberReads     map[uint64]bool
	fault           error
	network         protocol.NetworkInstanceID
	empty           [depth + 1]digest
	root            *node
}

func New(network protocol.NetworkInstanceID) *Tree {
	t := &Tree{network: network}
	t.empty[0] = hash(emptyDomain, network[:])
	for h := 1; h <= depth; h++ {
		v := t.empty[h-1]
		t.empty[h] = hash(nodeDomain, v[:], v[:])
	}
	return t
}
func (t *Tree) digest(n *node, height int) digest {
	if n == nil {
		return t.empty[height]
	}
	return n.hash
}
func (t *Tree) Root() ConsensusStateRoot { return ConsensusStateRoot(t.digest(t.root, depth)) }
func branch(key digest, level int) byte  { return (key[level/8] >> (7 - level%8)) & 1 }
func child(n *node, b byte) *node {
	if n == nil {
		return nil
	}
	return n.children[b]
}
func (t *Tree) leafAt(p digest) *node {
	t.touch(p)
	n := t.root
	for i := 0; i < depth && n != nil; i++ {
		n = child(n, branch(p, i))
	}
	return n
}

type change struct {
	path  digest
	typed *node
}

func (t *Tree) write(n *node, changes []change, level int) *node {
	if len(changes) == 0 {
		return n
	}
	if level == depth {
		return changes[0].typed
	}
	split := 0
	for split < len(changes) && branch(changes[split].path, level) == 0 {
		split++
	}
	left := t.write(child(n, 0), changes[:split], level+1)
	right := t.write(child(n, 1), changes[split:], level+1)
	if left == nil && right == nil {
		return nil
	}
	leftHash, rightHash := t.digest(left, depth-level-1), t.digest(right, depth-level-1)
	return &node{children: [2]*node{left, right}, hash: hash(nodeDomain, leftHash[:], rightHash[:])}
}

type bitmap struct {
	bits, helpers []byte
	count         int
}

func (b *bitmap) add(n *node) {
	i := b.count
	b.count++
	if i%8 == 0 {
		b.bits = append(b.bits, 0)
	}
	if n != nil {
		b.bits[i/8] |= 1 << (i % 8)
		b.helpers = append(b.helpers, n.hash[:]...)
	}
}

// SiblingProof returns the canonical bitmap and non-default sibling hashes for an authenticated path.
func (t *Tree) SiblingProof(p protocol.Hash) []byte {
	var siblings [depth]*node
	n := t.root
	for i := range depth {
		b := branch(p, i)
		siblings[depth-i-1] = child(n, 1-b)
		n = child(n, b)
	}
	var proof bitmap
	for _, s := range siblings {
		proof.add(s)
	}
	return append(proof.bits, proof.helpers...)
}

func (t *Tree) PutTypedValue(namespace uint16, key []byte, valueRoot protocol.Hash) (protocol.Hash, error) {
	if namespace <= 2 {
		return digest{}, errors.New("reserved namespace")
	}
	path := TypedPath(t.network, namespace, key)
	t.touch(path)
	if t.fault != nil {
		return digest{}, t.fault
	}
	leaf := hash(leafDomain, path[:], le16(namespace), le16(1), valueRoot[:])
	t.root = t.write(t.root, []change{{path: path, typed: &node{hash: leaf}}}, 0)
	return path, nil
}

// PutLedgerValue installs a typed leaf with its authenticated SSZ preimage for payment processing.
func (t *Tree) PutLedgerValue(namespace uint16, key []byte, root protocol.Hash, data []byte) (protocol.Hash, error) {
	path, err := t.PutTypedValue(namespace, key, root)
	if err == nil {
		item := t.leafAt(path)
		item.data, item.namespace = data, namespace
	}
	return path, err
}

func (t *Tree) removeTyped(namespace uint16, key []byte) {
	path := TypedPath(t.network, namespace, key)
	t.touch(path)
	t.root = t.write(t.root, []change{{path: path}}, 0)
}

type digest = protocol.Hash
type ConsensusStateRoot digest
type Address [20]byte

func le16(i uint16) []byte           { return binary.LittleEndian.AppendUint16(nil, i) }
func domain(label string) (d digest) { copy(d[:], label); return }

var (
	keyDomain   = domain("METIS_STATE_KEY")
	leafDomain  = domain("METIS_STATE_LEAF")
	nodeDomain  = domain("METIS_STATE_NODE")
	emptyDomain = domain("METIS_STATE_EMPTY")
)

func hash(d digest, fields ...[]byte) digest {
	return protocol.Keccak256(bytes.Join(append([][]byte{d[:]}, fields...), nil))
}

// TypedPath returns the native state path for a versioned network.
func TypedPath(network protocol.NetworkInstanceID, namespace uint16, key []byte) protocol.Hash {
	return hash(keyDomain, network[:], le16(namespace), key)
}

// VerifyTypedProof opens an existing typed leaf using the compact, bottom-up
// bitmap returned by SiblingProof. Frontier proofs use a different traversal.
func VerifyTypedProof(network protocol.NetworkInstanceID, root ConsensusStateRoot, namespace uint16, key []byte, value protocol.Hash, proof []byte) error {
	if len(proof) < siblingBitmapBytes {
		return errors.New("truncated state proof bitmap")
	}
	path := TypedPath(network, namespace, key)
	current := hash(leafDomain, path[:], le16(namespace), le16(1), value[:])
	reader := frontierReader{Tree: New(network), bitmap: proof[:siblingBitmapBytes], helpers: proof[siblingBitmapBytes:]}
	for h := range depth {
		sibling, err := reader.sibling(depth - h)
		if err != nil {
			return err
		}
		other := reader.digest(sibling, h)
		if branch(path, depth-h-1) == 0 {
			current = hash(nodeDomain, current[:], other[:])
		} else {
			current = hash(nodeDomain, other[:], current[:])
		}
	}
	if len(reader.helpers) != 0 || ConsensusStateRoot(current) != root {
		return errors.New("invalid typed state proof")
	}
	return nil
}
