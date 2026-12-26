use crate::{NetworkInstanceID, keccak256};
use std::{borrow::Cow, cell::RefCell, collections::BTreeMap, sync::OnceLock};
type Bytes = [u8; 32];
type Result<T> = std::result::Result<T, &'static str>;
pub(crate) const DEPTH: usize = 256;
/// The bytes of a label, zero-padded, before the fields of every preimage.
const LABEL: usize = 32;

pub(crate) fn hash(label: &[u8], fields: &[&[u8]]) -> Bytes {
    // Every fixed-size preimage fits: only an unusually long key does not.
    let mut short = [0; 160];
    let length = LABEL + fields.iter().map(|field| field.len()).sum::<usize>();
    let mut long = Vec::new();
    let input = if length <= short.len() {
        &mut short[..length]
    } else {
        long.resize(length, 0);
        &mut long[..]
    };

    input[..label.len()].copy_from_slice(label);
    let mut at = LABEL;
    for field in fields {
        input[at..at + field.len()].copy_from_slice(field);
        at += field.len();
    }
    keccak256(input).0
}

/// The preimage of a node, reused along a path. Aligned, so that children are
/// copied by words.
#[repr(C, align(4))]
struct NodeInput([u8; LABEL + 64]);

impl NodeInput {
    fn new() -> Self {
        let label = b"METIS_STATE_NODE";
        let mut input = [0; LABEL + 64];
        input[..label.len()].copy_from_slice(label);
        Self(input)
    }

    fn hash(&mut self, left: &Bytes, right: &Bytes) -> Bytes {
        self.0[LABEL..LABEL + 32].copy_from_slice(left);
        self.0[LABEL + 32..].copy_from_slice(right);
        keccak256(&self.0).0
    }
}

pub(crate) fn take<'a>(data: &mut &'a [u8], count: usize) -> Result<&'a [u8]> {
    let (front, rest) = data.split_at_checked(count).ok_or("truncated proof")?;
    *data = rest;
    Ok(front)
}
pub(crate) fn bit(key: &Bytes, level: usize) -> bool {
    key[level / 8] & (0x80 >> (level % 8)) != 0
}

#[derive(Clone, Copy)]
pub(crate) struct Helpers<'a> {
    pub(crate) bits: &'a [u8],
    pub(crate) hashes: &'a [u8],
    pub(crate) index: usize,
}
impl<'a> Helpers<'a> {
    pub(crate) fn next<'e>(&mut self, default: &'e Bytes) -> Result<&'e Bytes>
    where
        'a: 'e,
    {
        let i = self.index;
        self.index += 1;
        if self.bits.get(i / 8).ok_or("truncated proof")? & (1 << (i % 8)) == 0 {
            return Ok(default);
        }
        let sibling = take(&mut self.hashes, 32)?.try_into().unwrap();
        if sibling == default {
            return Err("redundant default helper");
        }
        Ok(sibling)
    }
}

/// The roots of empty subtrees by height.
pub(crate) type Empty = [Bytes; DEPTH + 1];

/// The empty subtrees of `network`. Those of the first network asked for are
/// kept: a replay opens one frontier per height, all of one network.
pub(crate) fn empty_nodes(network: NetworkInstanceID) -> Cow<'static, Empty> {
    static FIRST: OnceLock<(NetworkInstanceID, Empty)> = OnceLock::new();
    let (first, empty) = FIRST.get_or_init(|| (network, compute_empty_nodes(network)));
    if *first == network {
        Cow::Borrowed(empty)
    } else {
        Cow::Owned(compute_empty_nodes(network))
    }
}

fn compute_empty_nodes(network: NetworkInstanceID) -> Empty {
    let mut empty = [[0; 32]; DEPTH + 1];
    let mut input = NodeInput::new();
    empty[0] = hash(b"METIS_STATE_EMPTY", &[&(network.0).0]);
    for h in 1..=DEPTH {
        empty[h] = input.hash(&empty[h - 1], &empty[h - 1]);
    }
    empty
}

pub(crate) struct Leaf {
    pub(crate) path: Bytes,
    pub(crate) before: Bytes,
    pub(crate) after: Bytes,
}
/// The siblings of the only opened leaf below a node at `level` that are not
/// empty subtrees, with the level of their parent, the deepest first.
///
/// The proof lists the helpers of a node's left subtree before those of its
/// right one: a left sibling comes on the way down, a right one on the way up.
/// Few helpers are given, for levels near the top: only those are looked at.
fn siblings<'a>(
    path: &Bytes,
    level: usize,
    empty: &Empty,
    helpers: &mut Helpers<'a>,
) -> Result<Vec<(usize, &'a Bytes)>> {
    let start = helpers.index;
    let end = start + (DEPTH - level);
    if end > helpers.bits.len() * 8 {
        return Err("truncated proof");
    }
    helpers.index = end;

    // A sibling is left of the path where the path goes right.
    let left = (level..level.next_multiple_of(8))
        .filter(|&l| bit(path, l))
        .count()
        + path[level.div_ceil(8)..]
            .iter()
            .map(|byte| byte.count_ones() as usize)
            .sum::<usize>();
    // The level of the `n`-th node from `level` on where the path goes `right`.
    let nth = |n: usize, right: bool| {
        (level..DEPTH)
            .filter(|&l| bit(path, l) == right)
            .nth(n)
            .expect("one helper for every level")
    };

    let mut found = Vec::new();
    for at in start / 8..end.div_ceil(8) {
        let mut byte = helpers.bits[at];
        while byte != 0 {
            let i = at * 8 + byte.trailing_zeros() as usize;
            byte &= byte - 1;
            if !(start..end).contains(&i) {
                continue;
            }
            let l = if i - start < left {
                nth(i - start, true)
            } else {
                nth(end - 1 - i, false)
            };
            let sibling = take(&mut helpers.hashes, 32)?.try_into().unwrap();
            if sibling == &empty[DEPTH - l - 1] {
                return Err("redundant default helper");
            }
            found.push((l, sibling));
        }
    }
    found.sort_unstable_by_key(|&(l, _)| std::cmp::Reverse(l));
    Ok(found)
}

/// A leaf and the levels above it that have only empty siblings.
#[derive(Clone, Copy)]
struct Stem {
    network: Bytes,
    value: Bytes,
    /// The level of `node`, reached from the leaf over empty siblings.
    level: usize,
    node: Bytes,
}

/// Stems kept at most, for a process that replays without end.
const STEMS: usize = 4096;

thread_local! {
    /// The last stem of every path. Most levels of a path have empty siblings,
    /// and the value a height leaves in a leaf is the one the next height that
    /// opens it starts from: its stem is the same hashes over again.
    static LAST: RefCell<BTreeMap<Bytes, Stem>> = const { RefCell::new(BTreeMap::new()) };
}

/// The node at level `to` above the leaf `path` holding `value`, where every
/// sibling from there down is empty.
fn stem(path: &Bytes, value: Bytes, to: usize, empty: &Empty, input: &mut NodeInput) -> Bytes {
    LAST.with_borrow_mut(|last| {
        // The empty leaf names the network, the only other input of a stem.
        let network = empty[0];
        let (mut level, mut node) = match last.get(path) {
            Some(s) if s.network == network && s.value == value && s.level >= to => {
                (s.level, s.node)
            }
            _ => (DEPTH, value),
        };
        while level > to {
            level -= 1;
            let sibling = &empty[DEPTH - level - 1];
            node = if bit(path, level) {
                input.hash(sibling, &node)
            } else {
                input.hash(&node, sibling)
            };
        }
        if last.len() >= STEMS && !last.contains_key(path) {
            last.clear();
        }
        let stem = Stem {
            network,
            value,
            level,
            node,
        };
        last.insert(*path, stem);
        node
    })
}

/// The root at `level` of the only opened leaf below it, holding `value`.
pub(crate) fn path_root(
    path: &Bytes,
    value: Bytes,
    level: usize,
    empty: &Empty,
    helpers: &mut Helpers<'_>,
) -> Result<Bytes> {
    let siblings = siblings(path, level, empty, helpers)?;
    // Every sibling from this level down is empty.
    let top = siblings.first().map_or(level, |(l, _)| l + 1);
    let mut input = NodeInput::new();
    let mut root = if value == empty[0] {
        // An absent leaf among empty subtrees is in a larger empty subtree.
        empty[DEPTH - top]
    } else {
        stem(path, value, top, empty, &mut input)
    };

    let mut siblings = siblings.into_iter().peekable();
    for l in (level..top).rev() {
        let sibling = match siblings.next_if(|(at, _)| *at == l) {
            Some((_, sibling)) => sibling,
            None => &empty[DEPTH - l - 1],
        };
        root = if bit(path, l) {
            input.hash(sibling, &root)
        } else {
            input.hash(&root, sibling)
        };
    }
    Ok(root)
}

/// The root at `level` over `leaves`, in the order of their paths. `single`
/// gives the root of a subtree with one leaf, by the index of the leaf from
/// `first` on and the level, and takes the helpers of that subtree.
pub(crate) fn root<'a, F>(
    leaves: &[Leaf],
    first: usize,
    level: usize,
    empty: &Empty,
    helpers: &mut Helpers<'a>,
    single: &mut F,
) -> Result<Bytes>
where
    F: FnMut(usize, &Leaf, usize, &mut Helpers<'a>) -> Result<Bytes>,
{
    match leaves {
        [] => return helpers.next(&empty[DEPTH - level]).copied(),
        [leaf] => return single(first, leaf, level, helpers),
        _ => {}
    }
    // Two leaves of one path: the callers order them strictly.
    if level == DEPTH {
        return Err("repeated leaf");
    }
    let (left, right) = leaves.split_at(leaves.partition_point(|v| !bit(&v.path, level)));
    let l = root(left, first, level + 1, empty, helpers, single)?;
    let r = root(right, first + left.len(), level + 1, empty, helpers, single)?;
    Ok(NodeInput::new().hash(&l, &r))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{Hash, frontier::Frontier};
    use alloy_rlp::{Encodable, encode_list};

    fn node(left: &Bytes, right: &Bytes) -> Bytes {
        hash(b"METIS_STATE_NODE", &[left, right])
    }

    /// The definition: a node for every level above an opened leaf, both roots
    /// at once.
    fn reference<'a>(
        leaves: &[Leaf],
        level: usize,
        empty: &'a Empty,
        helpers: &mut Helpers<'a>,
    ) -> Result<(Bytes, Bytes)> {
        if leaves.is_empty() {
            let h = *helpers.next(&empty[DEPTH - level])?;
            return Ok((h, h));
        }
        if level == DEPTH {
            return Ok((leaves[0].before, leaves[0].after));
        }
        let (left, right) = leaves.split_at(leaves.partition_point(|v| !bit(&v.path, level)));
        let (l0, l1) = reference(left, level + 1, empty, helpers)?;
        let (r0, r1) = reference(right, level + 1, empty, helpers)?;
        Ok((node(&l0, &r0), node(&l1, &r1)))
    }

    /// The helpers of `opened` in a tree of `all`, in the order of the proof.
    fn prove(
        all: &[(Bytes, Bytes)],
        opened: &[Leaf],
        level: usize,
        empty: &Empty,
        out: &mut Vec<(Bytes, bool)>,
    ) -> Bytes {
        let subtree = if all.is_empty() {
            empty[DEPTH - level]
        } else if level == DEPTH {
            all[0].1
        } else {
            let (l, r) = all.split_at(all.partition_point(|v| !bit(&v.0, level)));
            let (ol, or) = opened.split_at(opened.partition_point(|v| !bit(&v.path, level)));
            // Nothing is listed below a subtree without an opened leaf.
            let mut unused = Vec::new();
            let out = if opened.is_empty() {
                &mut unused
            } else {
                &mut *out
            };
            node(
                &prove(l, ol, level + 1, empty, out),
                &prove(r, or, level + 1, empty, out),
            )
        };
        if opened.is_empty() {
            out.push((subtree, subtree != empty[DEPTH - level]));
        } else if all.is_empty() && level < DEPTH {
            let (ol, or) = opened.split_at(opened.partition_point(|v| !bit(&v.path, level)));
            prove(&[], ol, level + 1, empty, out);
            prove(&[], or, level + 1, empty, out);
        }
        subtree
    }

    #[test]
    fn a_stem_is_the_hashes_it_replaces() {
        let networks = [1, 2].map(|n| {
            let network = NetworkInstanceID(Hash([n; 32]));
            compute_empty_nodes(network)
        });
        let mut state = 0x9e37_79b9_7f4a_7c15u64;
        let mut next = |n: usize| {
            state ^= state << 13;
            state ^= state >> 7;
            state ^= state << 17;
            state as usize % n
        };
        // Few paths, values and levels, so that most stems are kept from a
        // call before: of the same leaf, of another value, longer or shorter.
        for _ in 0..3_000 {
            let empty = &networks[next(2)];
            let path = [[0x5a, 0xa5, 0x0f][next(3)]; 32];
            let value = [next(3) as u8 + 1; 32];
            let to = [0, 3, 200, 240, 255][next(5)];
            let expected = (to..DEPTH).rev().fold(value, |root, l| {
                let sibling = &empty[DEPTH - l - 1];
                if bit(&path, l) {
                    node(sibling, &root)
                } else {
                    node(&root, sibling)
                }
            });
            assert_eq!(
                stem(&path, value, to, empty, &mut NodeInput::new()),
                expected
            );
        }
    }

    #[test]
    fn stems_kept_are_bounded() {
        let empty = compute_empty_nodes(NetworkInstanceID(Hash([3; 32])));
        for i in 0..STEMS as u32 + 10 {
            let mut path = [0; 32];
            path[..4].copy_from_slice(&i.to_be_bytes());
            stem(&path, [1; 32], DEPTH - 1, &empty, &mut NodeInput::new());
        }
        LAST.with_borrow(|last| assert!(last.len() <= STEMS));
    }

    fn pack(helpers: &[(Bytes, bool)]) -> (Vec<u8>, Vec<u8>) {
        let mut bits = vec![0; helpers.len().div_ceil(8)];
        let mut hashes = Vec::new();
        for (i, (h, present)) in helpers.iter().enumerate() {
            if *present {
                bits[i / 8] |= 1 << (i % 8);
                hashes.extend_from_slice(h);
            }
        }
        (bits, hashes)
    }

    fn encode(leaves: &[Leaf], bits: &[u8], hashes: &[u8]) -> Vec<u8> {
        let rows: Vec<_> = leaves
            .iter()
            .map(|l| vec![l.path.as_slice(), l.before.as_slice(), &[][..]])
            .collect();
        let proof: [&dyn Encodable; 3] = [&rows, &bits, &hashes];
        let mut out = Vec::new();
        encode_list::<_, dyn Encodable>(&proof, &mut out);
        out
    }

    /// Random trees with present and absent opened leaves, some written: the
    /// frontier gives the roots of the definition, and rejects any changed proof.
    #[test]
    fn frontier_matches_the_definition() {
        let mut counter = 0u64;
        let mut random = || {
            counter += 1;
            keccak256(&counter.to_le_bytes()).0
        };
        for round in 0..40usize {
            // Alternate networks: only the first one's empty subtrees are kept.
            let network = NetworkInstanceID(Hash([(round % 3) as u8; 32]));
            let empty = empty_nodes(network);
            let mut all: Vec<_> = (0..round * 2).map(|_| (random(), random())).collect();
            // Neighbours that part at the last level, and one level above it.
            for flip in [1, 2] {
                if let Some(&(mut path, _)) = all.first() {
                    path[31] ^= flip;
                    all.push((path, random()));
                }
            }
            all.sort_unstable();

            let mut leaves: Vec<_> = all
                .iter()
                .filter(|(path, _)| path[7] % 3 != 0)
                .map(|&(path, before)| Leaf {
                    path,
                    before,
                    after: before,
                })
                .collect();
            for _ in 0..round % 5 {
                leaves.push(Leaf {
                    path: random(),
                    before: empty[0],
                    after: empty[0],
                });
            }
            leaves.sort_unstable_by_key(|l| l.path);
            if leaves.is_empty() {
                continue;
            }

            let mut helpers = Vec::new();
            let parent = prove(&all, &leaves, 0, &empty, &mut helpers);
            let (bits, hashes) = pack(&helpers);
            let encoded = encode(&leaves, &bits, &hashes);
            let mut frontier = Frontier::open(network, Hash(parent), &encoded).unwrap();
            assert_eq!(frontier.root().unwrap(), Hash(parent));

            // Write, delete and restore leaves, one after another.
            for step in 0..6 {
                let i = random()[0] as usize % leaves.len();
                let value = (step % 3 != 2).then(&mut random);
                frontier.write(leaves[i].path, 9, value).unwrap();
                leaves[i].after = value.map_or(empty[0], |v| {
                    hash(
                        b"METIS_STATE_LEAF",
                        &[
                            &leaves[i].path,
                            &9u16.to_le_bytes(),
                            &1u16.to_le_bytes(),
                            &v,
                        ],
                    )
                });
                let mut all_helpers = Helpers {
                    bits: &bits,
                    hashes: &hashes,
                    index: 0,
                };
                let (before, after) = reference(&leaves, 0, &empty, &mut all_helpers).unwrap();
                assert_eq!(before, parent);
                assert_eq!(frontier.root().unwrap(), Hash(after));
            }

            // Any other bitmap, helper or leaf is refused.
            let refused = |leaves: &[Leaf], bits: &[u8], hashes: &[u8]| {
                Frontier::open(network, Hash(parent), &encode(leaves, bits, hashes)).is_err()
            };
            let mut other = bits.clone();
            other[random()[0] as usize % bits.len()] ^= 1 << (round % 8);
            assert!(refused(&leaves, &other, &hashes));
            assert!(refused(&leaves, &[&bits[..], &[0]].concat(), &hashes));
            assert!(refused(&leaves, &bits, &[&hashes[..], &[0; 32]].concat()));
            if !hashes.is_empty() {
                let mut other = hashes.clone();
                other[random()[0] as usize % hashes.len()] ^= 1;
                assert!(refused(&leaves, &bits, &other));
                assert!(refused(&leaves, &bits, &hashes[32..]));
            }
            leaves[0].before[0] ^= 1;
            assert!(refused(&leaves, &bits, &hashes));
        }
    }

    #[test]
    fn a_long_preimage_hashes_as_a_short_one() {
        for length in [0, 1, 127, 128, 129, 500] {
            let field = vec![7; length];
            let mut input = b"LABEL".to_vec();
            input.resize(LABEL, 0);
            input.extend_from_slice(&field);
            assert_eq!(hash(b"LABEL", &[&field]), keccak256(&input).0);
        }
    }
}
