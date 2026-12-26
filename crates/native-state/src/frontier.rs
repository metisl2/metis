//! Open the CL frontier carried in a Go Replay Witness and apply typed SSZ value roots.
use crate::{
    Hash, NetworkInstanceID,
    smt::{Empty, Helpers, Leaf, empty_nodes, hash, path_root, root},
};
use alloy_rlp::Header;
use std::borrow::Cow;
type Root = [u8; 32];
type Result<T> = std::result::Result<T, &'static str>;
const MAX_LEAVES: usize = 4096;
const MAX_OPENED_VALUE_BYTES: usize = 2 + 4 + crate::MAX_PUBLIC_KEY_BYTES;

pub struct Frontier<'a> {
    leaves: Vec<Leaf>,
    preimages: Vec<Cow<'a, [u8]>>,
    bits: &'a [u8],
    siblings: &'a [u8],
    empty: Cow<'static, Empty>,
    parent: Hash,
    /// By leaf, the subtree of the parent state it is the only opened leaf of.
    subtrees: Vec<Subtree<'a>>,
}

/// A subtree with one opened leaf, as `open` hashed it.
struct Subtree<'a> {
    root: Root,
    /// The helpers after those of the subtree.
    next: Helpers<'a>,
}

impl<'a> Frontier<'a> {
    pub fn open(network: NetworkInstanceID, parent: Hash, encoded: &'a [u8]) -> Result<Self> {
        let malformed = "malformed native frontier";
        let list = |input: &mut &'a [u8]| Header::decode_bytes(input, true).map_err(|_| malformed);
        let bytes =
            |input: &mut &'a [u8]| Header::decode_bytes(input, false).map_err(|_| malformed);
        let mut input = encoded;
        let mut proof = list(&mut input)?;
        let mut rows = list(&mut proof)?;
        let mut out = Self {
            leaves: Vec::new(),
            preimages: Vec::new(),
            bits: bytes(&mut proof)?,
            siblings: bytes(&mut proof)?,
            empty: empty_nodes(network),
            parent,
            subtrees: Vec::new(),
        };
        if !input.is_empty() || !proof.is_empty() {
            return Err(malformed);
        }
        while !rows.is_empty() {
            if out.leaves.len() == MAX_LEAVES {
                return Err("native frontier exceeds leaf budget");
            }
            let mut row = list(&mut rows)?;
            let path = bytes(&mut row)?.try_into().map_err(|_| malformed)?;
            let before = bytes(&mut row)?.try_into().map_err(|_| malformed)?;
            let data = bytes(&mut row)?;
            if !row.is_empty() {
                return Err(malformed);
            }
            if out
                .leaves
                .last()
                .is_some_and(|previous| previous.path >= path)
            {
                return Err("unordered native witness leaves");
            }
            if data.len() > MAX_OPENED_VALUE_BYTES || before == out.empty[0] && !data.is_empty() {
                return Err("invalid native preimage");
            }
            out.leaves.push(Leaf {
                path,
                before,
                after: before,
            });
            out.preimages.push(data.into());
        }
        out.authenticate()?;
        Ok(out)
    }

    /// Check the leaves and the helpers against the parent root, and keep the
    /// root of every subtree with one leaf for [`Self::root`].
    fn authenticate(&mut self) -> Result<()> {
        let mut helpers = Helpers {
            bits: self.bits,
            hashes: self.siblings,
            index: 0,
        };
        let mut subtrees = Vec::with_capacity(self.leaves.len());
        let before = root(
            &self.leaves,
            0,
            0,
            &self.empty,
            &mut helpers,
            &mut |_, leaf, level, helpers| {
                let root = path_root(&leaf.path, leaf.before, level, &self.empty, helpers)?;
                subtrees.push(Subtree {
                    root,
                    next: *helpers,
                });
                Ok(root)
            },
        )?;
        let slots = helpers.index;
        if !helpers.hashes.is_empty()
            || self.bits.len() != slots.div_ceil(8)
            || !slots.is_multiple_of(8) && self.bits[slots / 8] >> (slots % 8) != 0
        {
            return Err("noncanonical native frontier");
        }
        if Hash(before) != self.parent {
            return Err("native frontier parent root mismatch");
        }
        self.subtrees = subtrees;
        Ok(())
    }
    fn index(&self, path: Root) -> Result<usize> {
        self.leaves
            .binary_search_by_key(&path, |l| l.path)
            .map_err(|_| "missing native witness path")
    }
    /// Bind the redundant archive bytes to a typed row whose root is authenticated separately.
    pub fn check_preimage(&self, path: Root, expected: &[u8]) -> Result<()> {
        let i = self.index(path)?;
        if self.leaves[i].before == self.empty[0] || self.preimages[i].as_ref() != expected {
            return Err("member row differs from native preimage");
        }
        Ok(())
    }

    pub fn require_absent(&self, path: Root) -> Result<()> {
        if self.leaves[self.index(path)?].after != self.empty[0] {
            return Err("member path already allocated");
        }
        Ok(())
    }
    /// The decoder must validate the schema and compute the SSZ hash_tree_root of the supplied preimage.
    pub fn read<T>(
        &self,
        path: Root,
        namespace: u16,
        decode: impl FnOnce(&[u8]) -> Result<(T, Root)>,
    ) -> Result<Option<T>> {
        let i = self.index(path)?;
        if self.leaves[i].after == self.empty[0] {
            return Ok(None);
        }
        let (value, root) = decode(&self.preimages[i])?;
        if leaf_hash(path, namespace, root) != self.leaves[i].after {
            return Err("native preimage commitment mismatch");
        }
        Ok(Some(value))
    }
    /// Replace an opened leaf with the hash of the transition's computed value.
    pub fn write(&mut self, path: Root, namespace: u16, value: Option<Root>) -> Result<()> {
        let i = self.index(path)?;
        self.leaves[i].after = value.map_or(self.empty[0], |v| leaf_hash(path, namespace, v));
        Ok(())
    }
    pub fn store(&mut self, path: Root, namespace: u16, root: Root, ssz: Vec<u8>) -> Result<()> {
        let i = self.index(path)?;
        self.leaves[i].after = leaf_hash(path, namespace, root);
        self.preimages[i] = ssz.into();
        Ok(())
    }
    /// The root with the leaves as written. Only the paths of changed leaves are
    /// hashed again: `open` authenticated the others, and the shape of the proof.
    pub fn root(&self) -> Result<Hash> {
        if self.leaves.iter().all(|leaf| leaf.after == leaf.before) {
            return Ok(self.parent);
        }
        let mut helpers = Helpers {
            bits: self.bits,
            hashes: self.siblings,
            index: 0,
        };
        root(
            &self.leaves,
            0,
            0,
            &self.empty,
            &mut helpers,
            &mut |i, leaf, level, helpers| {
                if leaf.after == leaf.before {
                    *helpers = self.subtrees[i].next;
                    return Ok(self.subtrees[i].root);
                }
                path_root(&leaf.path, leaf.after, level, &self.empty, helpers)
            },
        )
        .map(Hash)
    }
}
fn leaf_hash(path: Root, ns: u16, value: Root) -> Root {
    hash(
        b"METIS_STATE_LEAF",
        &[&path, &ns.to_le_bytes(), &1u16.to_le_bytes(), &value],
    )
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{namespace::SEQUENCER_BY_KEY_ID, smt::DEPTH, state_path};
    use alloy_rlp::{Encodable, encode_list};

    fn opening(path: Root, before: Root, data: &[u8], bitmap: &[u8]) -> Vec<u8> {
        let rows = vec![vec![path.as_slice(), before.as_slice(), data]];
        let proof: [&dyn Encodable; 3] = [&rows, &bitmap, &&[][..]];
        let mut out = Vec::new();
        encode_list::<_, dyn Encodable>(&proof, &mut out);
        out
    }

    #[test]
    fn reverse_binding_zero_and_absence_are_distinct() -> Result<()> {
        let network = NetworkInstanceID(Hash([7; 32]));
        let path = state_path(network, SEQUENCER_BY_KEY_ID, &[1; 32]);
        let empty = empty_nodes(network);
        let parent = Hash(empty[DEPTH]);
        let missing = opening(path, empty[0], &[], &[0; 32]);
        let mut frontier = Frontier::open(network, parent, &missing)?;
        frontier.require_absent(path)?;
        assert!(frontier.require_absent([1; 32]).is_err());
        let zero = 0u64.to_le_bytes();
        frontier.store(path, SEQUENCER_BY_KEY_ID, [0; 32], zero.to_vec())?;
        assert!(frontier.require_absent(path).is_err());
        let updated = frontier.root()?;
        assert_ne!(updated, parent);
        let leaf = leaf_hash(path, SEQUENCER_BY_KEY_ID, [0; 32]);
        let present = opening(path, leaf, &zero, &[0; 32]);
        let authenticated = Frontier::open(network, updated, &present)?;
        authenticated.check_preimage(path, &zero)?;
        assert!(authenticated.check_preimage(path, &[1; 8]).is_err());
        assert_eq!(
            authenticated.read(path, SEQUENCER_BY_KEY_ID, |bytes| {
                Ok((u64::from_le_bytes(bytes.try_into().unwrap()), [0; 32]))
            })?,
            Some(0)
        );
        assert!(
            authenticated
                .read(path, SEQUENCER_BY_KEY_ID, |_| Ok(((), [1; 32])))
                .is_err()
        );
        assert!(Frontier::open(network, parent, &present).is_err());
        assert!(
            Frontier::open(network, parent, &opening(path, empty[0], &zero, &[0; 32])).is_err()
        );
        assert!(Frontier::open(network, parent, &opening(path, empty[0], &[], &[0; 33])).is_err());
        Ok(())
    }
}
