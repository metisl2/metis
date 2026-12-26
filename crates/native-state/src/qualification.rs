//! Read-only eligibility at a signed Open.
use crate::{
    ConsensusStateRoot, Hash, MAX_BOND_BOOST_BPS, MAX_SEQUENCERS, NetworkInstanceID,
    namespace::{AUCTION, BOND, DISCIPLINE, IDENTITY, LAST_INDEX, REGISTERED},
    smt::{Helpers, Leaf, empty_nodes, hash, path_root, root},
    state_path,
};
use serde::{Deserialize, Serialize};
use tree_hash::{merkle_root, mix_in_length};

type Root = [u8; 32];
type Result<T> = std::result::Result<T, &'static str>;
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Member {
    active_gwei: u64,
    pending_gwei: u64,
    bid_balance_gwei: u64,
    jail_until: u64,
    slash_restricted: bool,
    exiting: bool,
    exited: bool,
    role: Role,
}
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
struct Role {
    #[serde(rename = "KeyID")]
    key_id: Root,
    owner: [u8; 20],
    beneficiary: [u8; 20],
    permission: bool,
    creation_height: u64,
}
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Statement {
    pub network: NetworkInstanceID,
    pub pre_root: ConsensusStateRoot,
    pub post_root: ConsensusStateRoot,
    pub open_time: u64,
    pub active: Vec<u64>,
}
#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Witness {
    min_bond: u64,
    max_bid: u64,
    max_bond_gwei: u64,
    #[serde(rename = "MaxBondBoostBPS")]
    max_bond_boost_bps: u64,
    last_sequencer_index: u64,
    has_sequencer_index: bool,
    registered: Vec<u64>,
    members: Vec<Member>,
    #[serde(with = "hex::serde")]
    bitmap: Vec<u8>,
    #[serde(with = "hex::serde")]
    helpers: Vec<u8>,
}
#[derive(Clone, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Interval {
    pub public: Statement,
    pub witness: Witness,
}

fn chunk(n: u64) -> Root {
    let mut r = [0; 32];
    r[..8].copy_from_slice(&n.to_le_bytes());
    r
}
fn merkle<const N: usize>(leaves: [Root; N]) -> Root {
    merkle_root(leaves.as_flattened(), N).0
}

/// SSZ List[uint64, 64]. A present empty list has its own root.
pub fn registered_root(registered: &[u64], last: u64) -> Result<Root> {
    if registered.len() > MAX_SEQUENCERS
        || !registered.is_sorted_by(|a, b| a < b)
        || registered.last().is_some_and(|&i| i > last)
    {
        return Err("invalid registered sequencer list");
    }
    let mut chunks = [[0; 32]; MAX_SEQUENCERS / 4];
    for (index, slot) in registered
        .iter()
        .zip(chunks.as_flattened_mut().as_chunks_mut::<8>().0)
    {
        slot.copy_from_slice(&index.to_le_bytes());
    }
    let root = merkle_root(chunks.as_flattened(), chunks.len());
    Ok(mix_in_length(&root, registered.len()).0)
}
impl Member {
    fn identity(&self) -> Root {
        let address = |a: [u8; 20]| {
            let mut r = [0; 32];
            r[..20].copy_from_slice(&a);
            r
        };
        let r = &self.role;
        merkle([
            r.key_id,
            address(r.owner),
            address(r.beneficiary),
            chunk(r.permission as u64),
            chunk(r.creation_height),
            [0; 32],
            [0; 32],
            [0; 32],
        ])
    }
    fn bond(&self) -> Root {
        merkle([
            chunk(self.active_gwei),
            chunk(self.pending_gwei),
            chunk(self.bid_balance_gwei),
            [0; 32],
        ])
    }
    fn discipline(&self) -> Root {
        merkle([
            chunk(self.jail_until),
            chunk(self.slash_restricted as u64),
            chunk(self.exiting as u64),
            chunk(self.exited as u64),
        ])
    }
}
pub fn execute(
    network: NetworkInstanceID,
    parent: ConsensusStateRoot,
    open_time: u64,
    witness: Witness,
) -> Result<Statement> {
    let reg = registered_root(&witness.registered, witness.last_sequencer_index)?;
    if !witness.has_sequencer_index
        && (witness.last_sequencer_index != 0 || !witness.registered.is_empty())
        || witness.members.len() != witness.registered.len()
        || witness.min_bond == 0
        || witness.max_bid == 0
        || witness.max_bond_gwei <= witness.min_bond
        || witness.max_bond_boost_bps > MAX_BOND_BOOST_BPS
    {
        return Err("invalid qualification inputs");
    }
    let mut active = Vec::new();
    let mut leaves = Vec::with_capacity(3 + 3 * witness.members.len());
    let empty = empty_nodes(network);
    let mut add = |ns: u16, key: &[u8], value: Root| {
        let path = state_path(network, ns, key);
        let leaf = if ns == LAST_INDEX && !witness.has_sequencer_index {
            empty[0]
        } else {
            hash(
                b"METIS_STATE_LEAF",
                &[&path, &ns.to_le_bytes(), &1u16.to_le_bytes(), &value],
            )
        };
        leaves.push(Leaf {
            path,
            before: leaf,
            after: leaf,
        });
    };
    add(
        AUCTION,
        &[],
        merkle([
            chunk(witness.min_bond),
            chunk(witness.max_bid),
            chunk(witness.max_bond_gwei),
            chunk(witness.max_bond_boost_bps),
        ]),
    );
    add(LAST_INDEX, &[], chunk(witness.last_sequencer_index));
    add(REGISTERED, &[], reg);
    for (i, m) in witness.registered.into_iter().zip(witness.members) {
        if m.exiting || m.exited {
            return Err("registered sequencer exiting");
        }
        let key = i.to_le_bytes();
        add(IDENTITY, &key, m.identity());
        add(BOND, &key, m.bond());
        add(DISCIPLINE, &key, m.discipline());
        if m.role.permission
            && !m.slash_restricted
            && m.active_gwei >= witness.min_bond
            && m.jail_until <= open_time
        {
            active.push(i);
        }
    }
    leaves.sort_unstable_by_key(|l| l.path);
    let mut helpers = Helpers {
        bits: &witness.bitmap,
        hashes: &witness.helpers,
        index: 0,
    };
    // The statement changes no leaf: the state before is the state after.
    let state = root(
        &leaves,
        0,
        0,
        &empty,
        &mut helpers,
        &mut |_, leaf, level, helpers| path_root(&leaf.path, leaf.before, level, &empty, helpers),
    )?;
    let slots = helpers.index;
    if !helpers.hashes.is_empty()
        || helpers.bits.len() != slots.div_ceil(8)
        || (!slots.is_multiple_of(8) && helpers.bits[slots / 8] >> (slots % 8) != 0)
    {
        return Err("noncanonical qualification frontier");
    }
    if Hash(state) != parent.0 {
        return Err("incorrect qualification parent root");
    }
    Ok(Statement {
        network,
        pre_root: parent,
        post_root: ConsensusStateRoot(Hash(state)),
        open_time,
        active,
    })
}
#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn fresh_registration() -> Result<()> {
        let raw =
            include_str!("../../../spec/testvectors/origin-queue-minbond/fresh.qualification.json");
        let sample: Interval = serde_json::from_str(raw).unwrap();
        let p = sample.public;
        let mut w = sample.witness;
        assert!(!w.has_sequencer_index);
        assert_eq!(w.last_sequencer_index, 0);
        assert!(w.registered.is_empty() && w.members.is_empty());
        assert!(p.active.is_empty());
        assert_eq!(p.pre_root, p.post_root);
        assert_eq!(execute(p.network, p.pre_root, p.open_time, w.clone())?, p);
        // An allocated index zero and an absent last-index leaf commit differently.
        w.has_sequencer_index = true;
        assert_eq!(
            execute(p.network, p.pre_root, p.open_time, w),
            Err("incorrect qualification parent root")
        );
        Ok(())
    }

    #[test]
    fn empty_registration() -> Result<()> {
        let raw =
            include_str!("../../../spec/testvectors/origin-queue-minbond/empty.qualification.json");
        let sample: Interval = serde_json::from_str(raw).unwrap();
        let p = sample.public;
        let mut w = sample.witness;
        assert!(w.has_sequencer_index);
        assert_eq!(w.last_sequencer_index, 1);
        assert!(w.registered.is_empty() && w.members.is_empty());
        assert!(p.active.is_empty());
        assert_eq!(p.pre_root, p.post_root);
        let frontier = w.bitmap.len() + w.helpers.len();
        let bytes = serde_json::to_vec(&w).unwrap().len();
        let started = std::time::Instant::now();
        assert_eq!(execute(p.network, p.pre_root, p.open_time, w.clone())?, p);
        eprintln!(
            "Empty Reg proof {:?}, Witness JSON {bytes} B, Frontier helpers and bitmap {frontier} B",
            started.elapsed()
        );
        w.has_sequencer_index = false;
        w.last_sequencer_index = 0;
        assert_eq!(
            execute(p.network, p.pre_root, p.open_time, w),
            Err("incorrect qualification parent root")
        );
        Ok(())
    }

    #[test]
    fn registered_bounds_and_length() {
        for size in [0, 1, 16, 17, 63, 64] {
            let indices: Vec<_> = (0..size).collect();
            assert!(registered_root(&indices, u64::MAX).is_ok());
        }
        assert_ne!(registered_root(&[], 0), registered_root(&[0], 0));
        assert!(registered_root(&[0, 17, 65, u64::MAX], u64::MAX).is_ok());
        for bad in [vec![0, 0], vec![1, 0], vec![66], (0..65).collect()] {
            assert!(registered_root(&bad, 65).is_err());
        }
    }

    #[test]
    fn witness_hex_stays_unprefixed() {
        let encoded = serde_json::json!({
            "MinBond":1, "MaxBid":1, "HasSequencerIndex":false, "LastSequencerIndex":0,
            "MaxBondGwei":2, "MaxBondBoostBPS":0, "Registered":[], "Members":[],
            "Bitmap":"00ff", "Helpers":"ab10"
        });
        let witness: Witness = serde_json::from_value(encoded.clone()).unwrap();
        assert_eq!(witness.bitmap, [0, 255]);
        assert_eq!(witness.helpers, [0xab, 0x10]);
        assert_eq!(serde_json::to_value(witness).unwrap(), encoded);
        for key in ["Bitmap", "Helpers"] {
            let mut prefixed = encoded.clone();
            prefixed[key] = format!("0x{}", encoded[key].as_str().unwrap()).into();
            assert!(
                serde_json::from_value::<Witness>(prefixed).is_err(),
                "{key}"
            );
        }
    }

    #[test]
    fn qualification_with_full_origin_and_queue() -> Result<()> {
        for (raw, active, bid) in [
            (
                include_str!("../../../spec/testvectors/origin-queue-minbond/4.qualification.json"),
                2,
                19997,
            ),
            (
                include_str!("../../../spec/testvectors/origin-queue-minbond/6.qualification.json"),
                16,
                19995,
            ),
        ] {
            let sample: Interval = serde_json::from_str(raw).unwrap();
            assert_eq!(sample.witness.registered, (0..16).collect::<Vec<_>>());
            assert_eq!(sample.witness.members[0].bid_balance_gwei, bid);
            let p = sample.public;
            assert_eq!(p.active, (0..active).collect::<Vec<_>>());
            assert_eq!(p.pre_root, p.post_root);
            assert_eq!(
                execute(p.network, p.pre_root, p.open_time, sample.witness)?,
                p
            );
        }
        Ok(())
    }

    #[test]
    fn all_registered_members_are_authenticated() -> Result<()> {
        for (raw, public, active) in [
            (
                include_str!("../../../spec/testvectors/minbond-interval/5.json"),
                include_str!("../../../spec/testvectors/minbond-interval/5.public.json"),
                16,
            ),
            (
                include_str!("../../../spec/testvectors/minbond-interval/7.json"),
                include_str!("../../../spec/testvectors/minbond-interval/7.public.json"),
                2,
            ),
        ] {
            let sample: Interval = serde_json::from_str(raw).unwrap();
            let p = sample.public;
            assert_eq!(p, serde_json::from_str::<Statement>(public).unwrap());
            assert_eq!(sample.witness.registered, (0..16).collect::<Vec<_>>());
            assert_eq!(p.active, (0..active).collect::<Vec<_>>());
            let run = |w| execute(p.network, p.pre_root, p.open_time, w);
            assert_eq!(run(sample.witness.clone())?, p);
            assert_eq!(p.pre_root, p.post_root);
            let mut skip = sample.witness.clone();
            skip.members.pop();
            assert!(run(skip).is_err());
            let mut wrong = sample.witness.clone();
            wrong.min_bond += 1;
            assert!(run(wrong).is_err());
            let mut unordered = sample.witness.clone();
            unordered.members.swap(0, 2);
            assert!(run(unordered).is_err());
            let mut excess = sample.witness.clone();
            excess.helpers.extend_from_slice(&[0; 32]);
            assert!(run(excess).is_err());
            let mut over_boost = sample.witness.clone();
            over_boost.max_bond_boost_bps = MAX_BOND_BOOST_BPS + 1;
            assert_eq!(run(over_boost), Err("invalid qualification inputs"));
            let mut exited = sample.witness.clone();
            exited.members[0].exited = true;
            assert_eq!(run(exited), Err("registered sequencer exiting"));
            let mut removed = sample.witness.clone();
            removed.registered.remove(0);
            removed.members.remove(0);
            assert!(run(removed).is_err());
            let mut hidden = sample.witness;
            hidden.members[2].role.permission ^= true;
            assert!(run(hidden).is_err());
        }
        Ok(())
    }
}
