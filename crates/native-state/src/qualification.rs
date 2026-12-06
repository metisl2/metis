//! Qualification at the common height, before applying the selected outcome.
use crate::{
    Hash, NetworkInstanceID,
    reward_state::ConsensusStateRoot,
    smt::{Helpers, Leaf, empty_nodes, hash, roots},
};
use crate::{
    MAX_SEQUENCERS,
    namespace::{AUCTION, BOND, DISCIPLINE, LAST_INDEX},
    state_path,
};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

type Root = [u8; 32];
type Result<T> = std::result::Result<T, &'static str>;
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Member {
    active_gwei: u64,
    pending_gwei: u64,
    ever_qualified: bool,
    jail_until: u64,
    slash_restricted: bool,
    exiting: bool,
    exited: bool,
}
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Statement {
    pub network: NetworkInstanceID,
    pub pre_root: ConsensusStateRoot,
    pub post_root: ConsensusStateRoot,
    pub member_count: usize,
    pub bond_writes: usize,
    pub discipline_writes: usize,
}
#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct Witness {
    min_bond: u64,
    max_bid: u64,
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
fn pair(a: &Root, b: &Root) -> Root {
    Sha256::new()
        .chain_update(a)
        .chain_update(b)
        .finalize()
        .into()
}
impl Member {
    fn bond(&self) -> Root {
        pair(
            &pair(&chunk(self.active_gwei), &chunk(self.pending_gwei)),
            &pair(&chunk(self.ever_qualified as u64), &[0; 32]),
        )
    }
    fn discipline(&self) -> Root {
        pair(
            &pair(
                &chunk(self.jail_until),
                &chunk(self.slash_restricted as u64),
            ),
            &pair(&chunk(self.exiting as u64), &chunk(self.exited as u64)),
        )
    }
}
pub fn execute(
    network: NetworkInstanceID,
    parent: ConsensusStateRoot,
    witness: Witness,
) -> Result<Statement> {
    let count = witness.members.len();
    if !(1..=MAX_SEQUENCERS).contains(&count) {
        return Err("invalid permanent member count");
    }
    let mut leaves = Vec::with_capacity(2 + 2 * count);
    let mut add = |ns: u16, key: &[u8], before: Root, after: Root| {
        let path = state_path(network, ns, key);
        let ns = ns.to_le_bytes();
        let leaf = |value: &Root| {
            hash(
                b"METIS_STATE_LEAF",
                &[&path, &ns, &1u16.to_le_bytes(), value],
            )
        };
        let old = leaf(&before);
        leaves.push(Leaf {
            path,
            before: old,
            after: if before == after { old } else { leaf(&after) },
        });
    };
    let auction = pair(&chunk(witness.min_bond), &chunk(witness.max_bid));
    add(AUCTION, &[], auction, auction);
    let last = chunk(count as u64);
    add(LAST_INDEX, &[], last, last);
    let mut bond_writes = 0;
    let mut discipline_writes = 0;
    for (i, mut m) in witness.members.into_iter().enumerate() {
        let index = (i as u64 + 1).to_le_bytes();
        let old_bond = m.bond();
        let old_discipline = m.discipline();
        if m.active_gwei >= witness.min_bond {
            m.ever_qualified = true;
        } else if m.ever_qualified {
            m.exiting = true;
        }
        m.exited = m.exiting && m.active_gwei == 0 && m.pending_gwei == 0;
        let bond = m.bond();
        let discipline = m.discipline();
        bond_writes += usize::from(old_bond != bond);
        discipline_writes += usize::from(old_discipline != discipline);
        add(BOND, &index, old_bond, bond);
        add(DISCIPLINE, &index, old_discipline, discipline);
    }
    leaves.sort_unstable_by_key(|l| l.path);
    let mut helpers = Helpers {
        bits: &witness.bitmap,
        hashes: &witness.helpers,
        index: 0,
    };
    let (before, after) = roots(&leaves, 0, &empty_nodes(network), &mut helpers)?;
    let slots = helpers.index;
    if !helpers.hashes.is_empty()
        || helpers.bits.len() != slots.div_ceil(8)
        || (!slots.is_multiple_of(8) && helpers.bits[slots / 8] >> (slots % 8) != 0)
    {
        return Err("noncanonical qualification frontier");
    }
    if Hash(before) != parent.0 {
        return Err("incorrect qualification parent root");
    }
    Ok(Statement {
        network,
        pre_root: parent,
        post_root: ConsensusStateRoot(Hash(after)),
        member_count: count,
        bond_writes,
        discipline_writes,
    })
}
#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn witness_hex_stays_unprefixed() {
        let encoded = serde_json::json!({
            "MinBond": 1,
            "MaxBid": 2,
            "Members": [],
            "Bitmap": "00ff",
            "Helpers": "ab10"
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
        for (raw, writes) in [
            (
                include_str!("../../../spec/testvectors/origin-queue-minbond/4.minbond.json"),
                (14, 0),
            ),
            (
                include_str!("../../../spec/testvectors/origin-queue-minbond/6.minbond.json"),
                (0, 14),
            ),
        ] {
            let sample: Interval = serde_json::from_str(raw).unwrap();
            let p = sample.public;
            assert_eq!(p.member_count, 16);
            assert_eq!((p.bond_writes, p.discipline_writes), writes);
            assert_eq!(execute(p.network, p.pre_root, sample.witness)?, p);
        }
        Ok(())
    }
    #[test]
    fn all_permanent_members_are_authenticated() -> Result<()> {
        for (raw, public, counts) in [
            (
                include_str!("../../../spec/testvectors/minbond-interval/5.json"),
                include_str!("../../../spec/testvectors/minbond-interval/5.public.json"),
                (14, 0),
            ),
            (
                include_str!("../../../spec/testvectors/minbond-interval/7.json"),
                include_str!("../../../spec/testvectors/minbond-interval/7.public.json"),
                (0, 14),
            ),
        ] {
            let sample: Interval = serde_json::from_str(raw).unwrap();
            assert_eq!(
                sample.public,
                serde_json::from_str::<Statement>(public).unwrap()
            );
            let p = sample.public;
            let run = |w| execute(p.network, p.pre_root, w);
            assert_eq!(run(sample.witness.clone())?, p);
            assert_eq!((p.bond_writes, p.discipline_writes), counts);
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
            let mut hidden = sample.witness;
            hidden.members[2].ever_qualified ^= true;
            assert!(run(hidden).is_err());
        }
        Ok(())
    }
}
