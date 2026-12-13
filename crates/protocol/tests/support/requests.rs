// Independent native STF for the real Hub-export and payment histories.
use super::*;
use alloy_primitives::U256;
use alloy_sol_types::{SolType, SolValue, sol, sol_data};
use metis_protocol::key_reveal::KeyRevealSidecar;
use sha2::{Digest, Sha256};
use std::cmp::Reverse;
use std::collections::{BinaryHeap, VecDeque};

const MAX_PENDING_KEY_REQUESTS: usize = 16;

sol! {
    struct HubItem {
        bytes32 schema; bytes32 instance; uint64 sequence; uint8 kind;
        uint64 entity; address applicant; address recipient; uint64 amount;
        uint64 enqueued; uint64[5] values; address beneficiary; bytes32 keyId;
    }
}

fn fields(items: &[u64]) -> Root {
    container(
        &items
            .iter()
            .map(|x| x.tree_hash_root().0)
            .collect::<Vec<_>>(),
    )
}
fn fixed(bytes: &[u8]) -> Root {
    tree_hash::merkle_root(bytes, bytes.len().div_ceil(32)).0
}
type Address = [u8; 20];
type Claim = (u16, u64, Address);

#[derive(Clone, Default)]
struct Entity {
    key: Vec<u8>,
    owner: Address,
    beneficiary: Address,
    permitted: bool,
    created: u64,
    active: u64,
    pending: u64,
    qualified: bool,
    jail: u64,
    restricted: bool,
    exiting: bool,
    exited: bool,
    nominee: Address,
    nomination: u64,
}
impl Entity {
    fn qualify(&mut self, min: u64) {
        self.qualified |= self.active >= min;
        self.exiting |= self.qualified && self.active < min;
        self.exited = self.exiting && self.active == 0 && self.pending == 0;
    }
}

#[derive(Default)]
struct Disposition {
    id: Root,
    seq: u64,
    entity: u64,
    amount: u64,
    mature: u64,
    enqueue: u64,
    accepted_h: u64,
    accepted_time: u64,
    position: u64,
    pending_since_h: u64,
    expires_at_h: u64,
    kind: u8,
    status: u8,
    caller: Address,
    to: Address,
}
impl Disposition {
    fn ssz(&self) -> Vec<u8> {
        let mut bytes = self.id.to_vec();
        for field in [
            self.seq,
            self.entity,
            self.amount,
            self.mature,
            self.enqueue,
            self.accepted_h,
            self.accepted_time,
            self.position,
            self.pending_since_h,
            self.expires_at_h,
        ] {
            bytes.extend_from_slice(&field.to_le_bytes());
        }
        bytes.extend([self.kind, self.status]);
        bytes.extend(self.caller);
        bytes.extend(self.to);
        bytes
    }

    fn root(&self) -> Root {
        container(&[
            self.id,
            self.seq.tree_hash_root().0,
            self.entity.tree_hash_root().0,
            self.amount.tree_hash_root().0,
            self.mature.tree_hash_root().0,
            self.enqueue.tree_hash_root().0,
            self.accepted_h.tree_hash_root().0,
            self.accepted_time.tree_hash_root().0,
            self.position.tree_hash_root().0,
            self.pending_since_h.tree_hash_root().0,
            self.expires_at_h.tree_hash_root().0,
            self.kind.tree_hash_root().0,
            self.status.tree_hash_root().0,
            fixed(&self.caller),
            fixed(&self.to),
        ])
    }
    fn claim(&self) -> Claim {
        (if self.kind == 3 { 1 } else { 2 }, self.entity, self.caller)
    }
}

struct RequestBatch<'a> {
    frozen: &'a [Entity],
    min: u64,
    delay: u64,
    timeout: u64,
    handed_over: Vec<bool>,
}

struct Model {
    pending: BTreeMap<u64, HubItem>,
    activated: BTreeMap<Root, u16>,
    entities: Vec<Entity>,
    validator: Vec<u8>,
    beneficiary: Address,
    claims: BTreeMap<Claim, (U256, U256)>,
    records: Vec<Disposition>,
    queue: VecDeque<u64>,
    heap: BinaryHeap<Reverse<(u64, u64)>>,
    paid: u64,
    tail: u64,
    pool: u64,
    penalty: u64,
    min: u64,
    max: u64,
    slash: u64,
    reward: u64,
    jail: u64,
    delay: u64,
    timeout: u64,
    da: [u64; 5],
    execution: [u64; 3],
}
impl Model {
    fn new(m: &Value, profile: &Value) -> Self {
        let e = &m["Economics"];
        let d = &m["DA"];
        Self {
            execution: ["TargetGasLimit", "MaxTransactions", "MaxCandidateBytes"]
                .map(|k| profile["ExecutionParameters"][k].as_u64().unwrap()),
            pending: Default::default(),
            activated: Default::default(),
            entities: m["Sequencers"]
                .as_array()
                .unwrap()
                .iter()
                .map(|s| Entity {
                    key: bytes(&s["Key"]),
                    owner: bytes(&s["Owner"]).try_into().unwrap(),
                    beneficiary: bytes(&s["Beneficiary"]).try_into().unwrap(),
                    active: s["BondGwei"].as_u64().unwrap(),
                    permitted: true,
                    qualified: s["BondGwei"].as_u64().unwrap()
                        >= m["MinBondGwei"].as_u64().unwrap(),
                    ..Default::default()
                })
                .collect(),
            validator: bytes(&m["Validator"]["Key"]),
            beneficiary: bytes(&m["Validator"]["Beneficiary"]).try_into().unwrap(),
            claims: Default::default(),
            records: vec![],
            queue: Default::default(),
            heap: Default::default(),
            paid: 0,
            tail: 0,
            pool: m["RewardPoolGwei"].as_u64().unwrap(),
            penalty: 0,
            min: m["MinBondGwei"].as_u64().unwrap(),
            max: m["MaxBidGwei"].as_u64().unwrap(),
            slash: e["SlashGwei"].as_u64().unwrap(),
            reward: e["FixedRewardGwei"].as_u64().unwrap(),
            jail: e["JailSeconds"].as_u64().unwrap(),
            delay: e["WithdrawalDelaySeconds"].as_u64().unwrap(),
            timeout: e["KeyRevealTimeout"].as_u64().unwrap(),
            da: [
                "BlobWeight",
                "ExecutionWeight",
                "Rate",
                "Minimum",
                "Maximum",
            ]
            .map(|k| d[k].as_u64().unwrap()),
        }
    }
    fn sync(&self, tree: &mut NativeTree) {
        let network = tree.network.clone();
        let key_id = |key: &[u8]| tagged(b"METIS_KEY_ID", &[&network, &1u16.to_le_bytes(), key]);
        for (id, algorithm) in &self.activated {
            tree.put(22, id, container(&[algorithm.tree_hash_root().0, *id]));
        }
        for (seq, request) in &self.pending {
            let disposition = &self.records[*seq as usize - 1];
            tree.put(
                23,
                &seq.to_le_bytes(),
                container(&[
                    fixed(&request.abi_encode()),
                    disposition.pending_since_h.tree_hash_root().0,
                    disposition.expires_at_h.tree_hash_root().0,
                ]),
            );
            match request.kind {
                7 => tree.put(26, &[], fields(&[*seq])),
                8 => tree.put(24, request.applicant.as_slice(), fields(&[*seq])),
                12 => tree.put(25, &request.entity.to_le_bytes(), fields(&[*seq])),
                _ => panic!("invalid indexed request"),
            }
        }
        tree.put(27, &[], fields(&[self.pending.len() as u64]));
        let mut enumeration = Vec::from_iter(self.pending.keys().flat_map(|seq| seq.to_le_bytes()));
        enumeration.resize(8 * MAX_PENDING_KEY_REQUESTS, 0);
        tree.put(28, &[], fixed(&enumeration));
        tree.put(
            3,
            &[],
            container(&[key_id(&self.validator), fixed(&self.beneficiary)]),
        );
        tree.put(6, &[], fields(&[self.min, self.max]));
        tree.put(
            7,
            &[],
            fields(&[
                self.entities.iter().map(|m| m.active).sum(),
                self.pool,
                self.penalty,
                self.entities.iter().map(|m| m.pending).sum(),
            ]),
        );
        tree.put(8, &[], fields(&[self.paid, self.tail, self.paid]));
        tree.put(10, &[], fields(&[self.entities.len() as u64]));
        tree.put(13, &[], fields(&[self.heap.len() as u64]));
        tree.put(14, &[], fields(&[self.records.len() as u64]));
        tree.put(
            15,
            &[],
            fields(&[self.slash, self.reward, self.jail, self.delay, self.timeout]),
        );
        tree.put(16, &[], fields(&self.da));
        tree.put(29, &[], fields(&self.execution));
        for (i, m) in self.entities.iter().enumerate() {
            let key = (i as u64 + 1).to_le_bytes();
            tree.put(
                4,
                &key,
                container(&[
                    key_id(&m.key),
                    fixed(&m.owner),
                    fixed(&m.beneficiary),
                    m.permitted.tree_hash_root().0,
                    m.created.tree_hash_root().0,
                ]),
            );
            tree.put(5, &key, fields(&[m.active, m.pending, m.qualified as u64]));
            tree.put(
                11,
                &key,
                fields(&[
                    m.jail,
                    m.restricted as u64,
                    m.exiting as u64,
                    m.exited as u64,
                ]),
            );
            tree.put(
                12,
                &key,
                container(&[fixed(&m.nominee), m.nomination.tree_hash_root().0]),
            );
        }
        for (&(ns, index, address), &(amount, reserve)) in &self.claims {
            let mut k = if ns == 2 {
                index.to_le_bytes().to_vec()
            } else {
                vec![]
            };
            k.extend(address);
            tree.put(
                ns,
                &k,
                container(&[amount.to_le_bytes::<32>(), reserve.to_le_bytes::<32>()]),
            );
        }
        for r in &self.records {
            tree.put(18, &r.seq.to_le_bytes(), r.root())
        }
        for (i, seq) in self.queue.iter().enumerate() {
            tree.put(19, &(self.paid + i as u64).to_le_bytes(), fields(&[*seq]))
        }
        for (i, Reverse((t, s))) in self.heap.as_slice().iter().enumerate() {
            tree.put(20, &(i as u64).to_le_bytes(), fields(&[*t, *s]))
        }
    }

    fn withdraw(&mut self, r: &ReplayRecord, actual: &Value, header: &[&[u8]]) {
        let list = actual.as_array().unwrap();
        assert_eq!(list.len(), self.queue.len().min(16));
        let mut encoded = Vec::with_capacity(list.len());
        for w in list {
            let seq = self.queue.pop_front().unwrap();
            let record = &mut self.records[seq as usize - 1];
            assert_eq!(record.status, 3, "FIFO item must be reserved");
            assert!(record.enqueue < (r.open.parent.e + 1));
            let num = |key: &str| {
                u64::from_str_radix(w[key].as_str().unwrap().trim_start_matches("0x"), 16).unwrap()
            };
            assert_eq!(
                (num("index"), num("validatorIndex"), num("amount")),
                (self.paid, record.entity, record.amount)
            );
            assert_eq!(bytes(&w["address"]), record.to);
            let fields: [&dyn Encodable; 4] = [
                &self.paid,
                &record.entity,
                &record.to.as_slice(),
                &record.amount,
            ];
            let mut item = Vec::new();
            encode_list::<_, dyn Encodable>(&fields, &mut item);
            encoded.push(item);
            if record.kind == 2 {
                let m = &mut self.entities[record.entity as usize - 1];
                m.pending -= record.amount;
                m.qualify(self.min);
            } else {
                let c = self.claims.get_mut(&record.claim()).unwrap();
                c.0 = c.0.checked_sub(U256::from(record.amount)).unwrap();
                c.1 = c.1.checked_sub(U256::from(record.amount)).unwrap();
            }
            record.status = 4;
            self.paid += 1;
        }
        assert_eq!(
            alloy_trie::root::ordered_trie_root_encoded(&encoded).as_slice(),
            rlp_bytes(header[16]),
            "withdrawalsRoot at H={}",
            r.header.height
        );
        for _ in 0..16 {
            let Some(&Reverse((at, seq))) = self.heap.peek() else {
                break;
            };
            if at > r.open.execution_time {
                break;
            }
            self.heap.pop();
            self.records[seq as usize - 1].position = self.tail;
            self.queue.push_back(seq);
            self.tail += 1;
            self.records[seq as usize - 1].enqueue = r.open.parent.e + 1;
        }
    }

    fn consume(
        &mut self,
        r: &ReplayRecord,
        x: HubItem,
        hub: &[u8],
        batch: &mut RequestBatch,
        reveal: Option<&KeyRevealSidecar>,
    ) -> Result<(), &'static str> {
        if reveal.is_none() && x.sequence != self.records.len() as u64 + 1 {
            return Err("hub request sequence mismatch");
        }
        assert_eq!(x.instance.0, r.open.instance);
        assert!((1..=r.open.height).contains(&x.enqueued));
        let seq = x.sequence.to_le_bytes();
        let id = tagged(b"METIS_HUB_REQUEST", &[x.instance.as_slice(), hub, &seq]);
        let mut d = Disposition {
            id,
            seq: x.sequence,
            entity: x.entity,
            amount: x.amount,
            kind: x.kind,
            caller: x.applicant.0.0,
            to: x.recipient.0.0,
            status: 1,
            ..Default::default()
        };
        let idx = x
            .entity
            .checked_sub(1)
            .and_then(|i| usize::try_from(i).ok());
        let min = batch.min;
        let delay = batch.delay;
        let parent = idx.and_then(|i| batch.frozen.get(i));
        let key_id =
            |key: &[u8]| tagged(b"METIS_KEY_ID", &[&x.instance.0, &1u16.to_le_bytes(), key]);
        let validator_same_key = x.keyId.0 == key_id(&self.validator);
        let key_occupied = (validator_same_key && (x.kind != 7 || reveal.is_none()))
            || self.entities.iter().enumerate().any(|(i, m)| {
                (x.kind != 12 || reveal.is_none() || Some(i) != idx) && key_id(&m.key) == x.keyId.0
            });
        let bond: u64 = self.entities.iter().map(|m| m.active).sum();
        let can_create = self.entities.len() < 16
            && x.amount > 0
            && d.caller != [0; 20]
            && d.to != [0; 20]
            && x.beneficiary.0.0 != [0; 20]
            && bond.checked_add(x.amount).is_some();
        let m = idx.and_then(|i| self.entities.get_mut(i));
        let owner = parent
            .zip(m.as_deref())
            .is_some_and(|(p, m)| p.owner == d.caller && p.owner == m.owner)
            && !batch.handed_over[idx.unwrap()];
        let mut enqueue = false;
        match x.kind {
            0 => {
                if let Some(m) = m
                    && !m.exiting
                    && x.amount > 0
                    && bond.checked_add(x.amount).is_some()
                    && m.created < x.enqueued
                    && parent.is_some()
                {
                    m.active += x.amount;
                    m.qualify(min);
                    d.status = 2
                }
            }
            1 => {
                if x.entity == 0 && x.amount > 0 && self.pool.checked_add(x.amount).is_some() {
                    self.pool += x.amount;
                    d.status = 2
                }
            }
            2 => {
                if let Some(m) = m
                    && owner
                    && d.to != [0; 20]
                    && x.amount > 0
                    && r.open.execution_time.checked_add(delay).is_some()
                    && (delay == 0 || self.heap.len() < i32::MAX as usize)
                    && x.amount <= m.active
                {
                    m.active -= x.amount;
                    m.pending += x.amount;
                    m.qualify(min);
                    d.status = 3;
                    d.mature = r.open.execution_time + delay;
                    if delay == 0 {
                        enqueue = true
                    } else {
                        self.heap.push(Reverse((d.mature, x.sequence)))
                    }
                }
            }
            3 | 4 => {
                if let Some(c) = self.claims.get_mut(&d.claim())
                    && x.amount > 0
                    && U256::from(x.amount) <= c.0.checked_sub(c.1).unwrap()
                    && d.to != [0; 20]
                {
                    c.1 += U256::from(x.amount);
                    d.status = 3;
                    enqueue = true
                }
            }
            5 => {
                if let Some(m) = m
                    && owner
                    && !m.exiting
                {
                    m.exiting = true;
                    m.qualify(min);
                    d.status = 2
                }
            }
            6 => {
                let v = x.values;
                match x.entity {
                    1 if v[2] > 0 && v[0] | v[1] != 0 && v[3] <= v[4] => {
                        self.da = v;
                        d.status = 2
                    }
                    2 if v[0] > 0 && v[1] > 0 && v[2] <= v[0] && v[3..] == [0, 0] => {
                        self.min = v[0];
                        self.max = v[1];
                        self.slash = v[2];
                        d.status = 2
                    }
                    3 if i64::try_from(v[1]).is_ok()
                        && i64::try_from(v[2]).is_ok()
                        && v[3..] == [0, 0] =>
                    {
                        self.reward = v[0];
                        self.jail = v[1];
                        self.delay = v[2];
                        d.status = 2
                    }
                    4 if v[0] >= 2 && i64::try_from(v[0]).is_ok() && v[1..] == [0; 4] => {
                        self.timeout = v[0];
                        d.status = 2;
                    }
                    5 if v[3..] == [0, 0] && v[..3] != [0; 3] => {
                        let max = [i64::MAX as u64, 65536, 8388608];
                        if (0..3).all(|i| v[i] == 0 || (v[i] > self.execution[i] && v[i] <= max[i]))
                        {
                            self.execution = std::array::from_fn(|i| self.execution[i].max(v[i]));
                            d.status = 2
                        }
                    }
                    _ => {}
                }
            }
            7 | 8 | 12 => {
                let Some(v) = reveal else {
                    if x.kind == 7 && validator_same_key {
                        if d.to != [0; 20] {
                            self.beneficiary = d.to;
                            d.status = 2;
                        }
                    } else {
                        let valid_role = match x.kind {
                            7 => d.to != [0; 20],
                            8 => can_create,
                            12 => owner && m.is_some_and(|m| !m.exiting),
                            _ => unreachable!(),
                        };
                        let busy = self.pending.values().any(|p| {
                            p.kind == x.kind
                                && match x.kind {
                                    7 => true,
                                    8 => p.applicant == x.applicant,
                                    12 => p.entity == x.entity,
                                    _ => unreachable!(),
                                }
                        });
                        if valid_role
                            && !key_occupied
                            && !busy
                            && self.pending.len() < MAX_PENDING_KEY_REQUESTS
                            && let Some(expires_at_h) = r.header.height.checked_add(batch.timeout)
                        {
                            d.status = 5;
                            d.pending_since_h = r.header.height;
                            d.expires_at_h = expires_at_h;
                            self.pending.insert(x.sequence, x.clone());
                        }
                    }
                    self.records.push(d);
                    return Ok(());
                };
                let id = tagged(
                    b"METIS_KEY_ID",
                    &[
                        &x.instance.0,
                        &v.reveal.algorithm.to_le_bytes(),
                        &v.public_key,
                    ],
                );
                let digest = tagged(b"METIS_OPERATOR_POP", &[&x.instance.0, hub, &seq, &id]);
                assert_eq!(v.reveal.algorithm, 1);
                assert_eq!(id, x.keyId.0);
                assert!(super::signing::verify_native_signature(
                    &v.public_key,
                    &digest,
                    &v.proof
                ));
                if !key_occupied {
                    if x.kind == 7 && d.to != [0; 20] {
                        self.validator = v.public_key.to_vec();
                        self.beneficiary = d.to;
                        d.status = 2
                    }
                    if x.kind == 12
                        && let Some(m) = m
                        && owner
                        && !m.exiting
                    {
                        m.key = v.public_key.to_vec();
                        d.status = 2
                    }
                    if x.kind == 8 && can_create {
                        self.entities.push(Entity {
                            key: v.public_key.to_vec(),
                            owner: d.caller,
                            beneficiary: x.beneficiary.0.0,
                            created: r.open.height,
                            active: x.amount,
                            qualified: x.amount >= min,
                            permitted: true,
                            ..Default::default()
                        });
                        d.entity = self.entities.len() as u64;
                        d.status = 2
                    }
                }
            }
            9 | 10 => {
                if let Some(m) = m
                    && !m.exiting
                {
                    m.permitted = x.kind == 9;
                    d.status = 2
                }
            }
            11 => {
                if let Some(m) = m
                    && owner
                    && !m.exiting
                    && d.to != [0; 20]
                {
                    m.beneficiary = d.to;
                    d.status = 2
                }
            }
            13 => {
                if let Some(m) = m
                    && owner
                    && !m.exiting
                {
                    m.nominee = d.to;
                    m.nomination = if d.to == [0; 20] { 0 } else { x.sequence };
                    d.status = 2
                }
            }
            14 => {
                if let (Some(m), Some(p)) = (m, parent)
                    && !m.exiting
                    && p.nominee != [0; 20]
                    && p.nominee == d.caller
                    && p.nomination == x.values[0]
                    && m.nominee == p.nominee
                    && m.nomination == p.nomination
                {
                    batch.handed_over[idx.unwrap()] = true;
                    m.owner = d.caller;
                    m.nominee = [0; 20];
                    m.nomination = 0;
                    d.status = 2
                }
            }
            15 => {
                if let Some(m) = m
                    && m.restricted
                    && !m.exiting
                {
                    m.restricted = false;
                    d.status = 2
                }
            }
            _ => panic!("unrecognized Hub operation"),
        }
        if d.status == 2
            && matches!(x.kind, 5 | 14)
            && let Some((&seq, _)) = self
                .pending
                .iter()
                .find(|(_, p)| p.kind == 12 && p.entity == x.entity)
        {
            self.pending.remove(&seq);
            self.records[seq as usize - 1].status = 6;
        }
        if d.status == 3 {
            d.accepted_h = r.header.height;
            d.accepted_time = r.open.execution_time;
        }
        if enqueue {
            d.position = self.tail;
            self.queue.push_back(x.sequence);
            self.tail += 1;
            d.enqueue = r.open.parent.e + 1
        }
        if let Some(v) = reveal {
            if d.status == 2 {
                self.activated.insert(x.keyId.0, v.reveal.algorithm);
            }
            let previous = &mut self.records[x.sequence as usize - 1];
            assert!(
                previous.pending_since_h < r.header.height
                    && r.header.height < previous.expires_at_h
            );
            d.pending_since_h = previous.pending_since_h;
            d.expires_at_h = previous.expires_at_h;
            *previous = d;
        } else {
            self.records.push(d);
        }
        Ok(())
    }
}

fn verified_access_list(data: &Value, header: &[&[u8]]) -> Vec<u8> {
    let bal = bytes(&data["AccessList"]);
    assert_eq!(keccak256(&bal).0.as_slice(), rlp_bytes(header[21]));
    bal
}

fn balance_changes(bal: &[u8], address: &[u8]) -> Vec<(u64, U256)> {
    let list = rlp_list(bal);
    let Some(row) = list
        .into_iter()
        .map(rlp_list)
        .find(|row| rlp_bytes(row[0]) == address)
    else {
        return vec![];
    };
    rlp_list(row[3])
        .into_iter()
        .map(rlp_list)
        .map(|v| {
            (
                decode_exact(v[0]).unwrap(),
                U256::from_be_slice(rlp_bytes(v[1])),
            )
        })
        .collect()
}

// The STF separately reconstructs and authenticates this BAL with REVM. Fold
// final writes across blocks to compare each tracked storage word and balance
// with the standalone geth reads exported by the producer.
fn compare_seeded_fields(
    model: &Model,
    data: &Value,
    header: &[&[u8]],
    escrow: &[u8],
    network: &[u8],
    slots: &mut BTreeMap<U256, U256>,
    balances: &mut BTreeMap<Vec<u8>, U256>,
) {
    let expected = &data["KeyRevealObservation"];
    let records = expected["Records"].as_array().unwrap();
    assert_eq!(model.records.len(), records.len());
    for (record, expected) in model.records.iter().zip(records) {
        assert_eq!(
            record.ssz(),
            bytes(expected),
            "RequestRecord {}",
            record.seq
        );
    }
    assert_eq!(
        model.pending.len() as u64,
        expected["Count"].as_u64().unwrap()
    );
    let pending = expected["Pending"].as_object().unwrap();
    assert_eq!(model.pending.len(), pending.len());
    for (sequence, request) in &model.pending {
        assert_eq!(request.abi_encode(), bytes(&pending[&sequence.to_string()]));
    }

    let mut ledger = BTreeMap::new();
    let mut enumeration = Vec::from_iter(model.pending.keys().flat_map(|seq| seq.to_le_bytes()));
    enumeration.resize(8 * MAX_PENDING_KEY_REQUESTS, 0);
    let path = |namespace, key: &[u8]| {
        tagged(
            b"METIS_STATE_KEY",
            &[network, &u16::to_le_bytes(namespace), key],
        )
    };
    ledger.insert(path(28, &[]), enumeration);
    for (&sequence, request) in &model.pending {
        let key = match request.kind {
            7 => path(26, &[]),
            8 => path(24, request.applicant.as_slice()),
            12 => path(25, &request.entity.to_le_bytes()),
            _ => panic!("invalid pending kind"),
        };
        ledger.insert(key, sequence.to_le_bytes().to_vec());
    }
    let observed: BTreeMap<Root, Vec<u8>> = expected["PendingLedger"]
        .as_object()
        .unwrap()
        .iter()
        .map(|(path, value)| {
            (
                bytes(&Value::String(path.clone())).try_into().unwrap(),
                bytes(value),
            )
        })
        .collect();
    assert_eq!(ledger, observed, "pending enumeration or reverse index");

    let bal = verified_access_list(data, header);
    if let Some(row) = rlp_list(&bal)
        .into_iter()
        .map(rlp_list)
        .find(|row| rlp_bytes(row[0]) == escrow)
    {
        for change in rlp_list(row[1]).into_iter().map(rlp_list) {
            let slot = U256::from_be_slice(rlp_bytes(change[0]));
            let last = rlp_list(rlp_list(change[1]).pop().unwrap());
            slots.insert(slot, U256::from_be_slice(rlp_bytes(last[1])));
        }
    }
    let storage = expected["Slots"].as_object().unwrap();
    // Two Bond words, five Tip record words, and one Escrow liability.
    assert_eq!(storage.len(), 7 * records.len() + 1);
    for (slot, expected) in storage {
        let key = U256::from_be_slice(&bytes(&Value::String(slot.clone())));
        assert_eq!(
            slots.get(&key).copied().unwrap_or_default(),
            U256::from_be_slice(&bytes(expected)),
            "Escrow slot {slot}"
        );
    }
    let observed = expected["Balances"].as_object().unwrap();
    let beneficiary = format!("0x{}", hex::encode(rlp_bytes(header[2])));
    assert!(
        observed.contains_key(&beneficiary),
        "missing payout {beneficiary}"
    );
    for (address, expected) in observed {
        let key = bytes(&Value::String(address.clone()));
        if let Some((_, balance)) = balance_changes(&bal, &key).last() {
            balances.insert(key.clone(), *balance);
        }
        assert_eq!(
            balances.get(&key).copied().unwrap_or_default(),
            U256::from_be_slice(&bytes(expected)),
            "balance at {address}"
        );
    }
}

fn assert_gwei_writes(bal: &[u8], address: &[u8], writes: &[(u64, u64)], height: u64) {
    let expected: Vec<_> = writes
        .iter()
        .map(|&(i, gwei)| (i, U256::from(gwei * 1_000_000_000)))
        .collect();
    assert_eq!(
        balance_changes(bal, address),
        expected,
        "refund/payment balance at H={height}"
    );
}

// Verify actual EL transfers at each transaction and at the post-transaction withdrawal.
fn verify_refunds(data: &Value, header: &[&[u8]], record: &ReplayRecord, escrow: &[u8]) {
    let height = record.header.height;
    let bal = verified_access_list(data, header);
    let mut first = [0u8; 20];
    first[18..].copy_from_slice(&0xcafe_u16.to_be_bytes());
    let mut second = [0u8; 20];
    second[18..].copy_from_slice(&0xbeef_u16.to_be_bytes());
    let (escrow_writes, first_writes, second_writes, statuses): (&[_], &[_], &[_], &[_]) =
        match height {
            1 => (
                &[(1, 100), (2, 130), (3, 150), (6, 30)],
                &[],
                &[],
                &[1, 1, 1, 1, 1],
            ),
            2 => (&[(1, 60), (2, 30)], &[(2, 30)], &[], &[1, 1, 0]),
            3 => (&[(1, 0)], &[(2, 1030)], &[(1, 30)], &[1]),
            _ => panic!("unexpected settlement height"),
        };
    for (address, writes) in [
        (escrow, escrow_writes),
        (&first[..], first_writes),
        (&second[..], second_writes),
    ] {
        assert_gwei_writes(&bal, address, writes, height);
    }
    let refund_calls: &[(usize, u64)] = match height {
        2 => &[(1, 2), (2, 2)],
        3 => &[(0, 6)],
        _ => &[],
    };
    verify_refund_receipts(data, header, record, escrow, statuses, refund_calls);
}

fn verify_refund_receipts(
    data: &Value,
    header: &[&[u8]],
    record: &ReplayRecord,
    escrow: &[u8],
    statuses: &[u8],
    refund_calls: &[(usize, u64)],
) {
    let receipts: Vec<_> = data["Receipts"]
        .as_array()
        .unwrap()
        .iter()
        .map(bytes)
        .collect();
    assert_eq!(
        alloy_trie::root::ordered_trie_root_encoded(&receipts).as_slice(),
        rlp_bytes(header[5])
    );
    let actual: Vec<u8> = receipts
        .iter()
        .map(|raw| {
            assert_eq!(raw[0], 2); // EIP-1559 transaction receipt
            decode_exact(rlp_list(&raw[1..])[0]).unwrap()
        })
        .collect();
    let input = Input::from_ssz_bytes(&record.original_input).unwrap();
    assert_eq!(input.transactions.len(), receipts.len());
    for &(index, sequence) in refund_calls {
        let tx = &input.transactions[index];
        assert_eq!(tx[0], 2);
        let envelope = rlp_list(&tx[1..]);
        assert_eq!(rlp_bytes(envelope[5]), escrow);
        let mut calldata = keccak256(b"claimRefund(uint64)").0[..4].to_vec();
        calldata.extend(sequence.abi_encode());
        assert_eq!(rlp_bytes(envelope[7]), calldata);
    }
    assert_eq!(actual, statuses);
}

type HubPrefix = sol_data::Array<sol_data::Bytes>;

fn decode_hub_prefix(raw: &[u8]) -> Result<<HubPrefix as SolType>::RustType, &'static str> {
    if raw.len() > 9280 {
        return Err("hub output exceeds byte budget");
    }
    let list = HubPrefix::abi_decode_validate(raw).map_err(|_| "invalid Hub ABI")?;
    if list.len() > 16 {
        return Err("oversized Hub prefix");
    }
    if list.abi_encode() != raw {
        return Err("noncanonical Hub prefix");
    }
    Ok(list)
}

#[test]
fn hub_prefix_vectors() {
    let path =
        Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors/hub-prefix.json.gz");
    let output = Command::new("gzip").arg("-dc").arg(path).output().unwrap();
    assert!(output.status.success());
    let rows: Vec<Value> = serde_json::from_slice(&output.stdout).unwrap();
    for row in rows {
        let raw = bytes(&row["data"]);
        let actual = decode_hub_prefix(&raw).and_then(|list| {
            list.iter()
                .map(|item| decode_hub_item(item, 0))
                .collect::<Result<Vec<_>, _>>()
        });
        let expected = row["error"].as_str().unwrap();
        if expected.is_empty() {
            let list = actual.unwrap();
            assert_eq!(list.len(), 1);
            let production = metis_protocol::hub::decode_prefix(&raw, 0).unwrap();
            let vector = &row["request"];
            let values: [u64; 5] = serde_json::from_value(vector["values"].clone()).unwrap();
            let want = (
                vector["sequence"].as_u64().unwrap(),
                vector["kind"].as_u64().unwrap() as u8,
                vector["amount"].as_u64().unwrap(),
                values,
            );
            assert_eq!(
                (
                    list[0].sequence,
                    list[0].kind,
                    list[0].amount,
                    list[0].values
                ),
                want
            );
            assert_eq!(
                (
                    production[0].sequence,
                    production[0].kind,
                    production[0].amount,
                    production[0].values
                ),
                want
            );
        } else {
            assert_eq!(actual.err(), Some(expected), "{}", row["name"]);
            assert!(
                metis_protocol::hub::decode_prefix(&raw, 0).is_err(),
                "{}",
                row["name"]
            );
        }
    }
}

fn decode_hub_item(raw: &[u8], current_schema_from: u64) -> Result<HubItem, &'static str> {
    if raw.len() != 512 {
        return Err("invalid Hub item length");
    }
    let initial = raw.starts_with(&fixed(b"METIS_REQUEST_INITIAL"));
    let encoded = raw;
    let item =
        <HubItem as SolValue>::abi_decode_validate(encoded).map_err(|_| "invalid Hub ABI")?;
    let schema = if initial {
        b"METIS_REQUEST_INITIAL".as_slice()
    } else {
        b"METIS_REQUEST_KEY_REVEAL".as_slice()
    };
    if item.abi_encode() != encoded || item.schema.as_slice() != fixed(schema) || item.kind > 15 {
        return Err("unsupported or noncanonical Hub request");
    }
    if initial != (item.enqueued < current_schema_from) {
        return Err("request Schema differs from enqueue profile");
    }
    Ok(item)
}

// The BAL contains the final value of each storage slot for each transaction index.
// Recover the outstanding Solidity mapping(uint64 => bytes) entry from H=1.
fn verify_hub_upgrade_writes(
    bal: &[u8],
    hub: &[u8],
    h: u64,
    final_code: Root,
    backlog: &mut Vec<u8>,
) {
    let list = rlp_list(bal);
    let row = list
        .into_iter()
        .map(rlp_list)
        .find(|a| rlp_bytes(a[0]) == hub)
        .unwrap();
    let codes = rlp_list(row[5]);
    let mut slots = BTreeMap::new();
    for change in rlp_list(row[1]).into_iter().map(rlp_list) {
        let slot = U256::from_be_slice(rlp_bytes(change[0]));
        let writes: Vec<(u64, U256)> = rlp_list(change[1])
            .into_iter()
            .map(rlp_list)
            .map(|w| {
                (
                    decode_exact(w[0]).unwrap(),
                    U256::from_be_slice(rlp_bytes(w[1])),
                )
            })
            .collect();
        slots.insert(slot, writes);
    }
    // Slot 3 packs exported in the low word and allocated immediately above it.
    let cursor =
        |exported: u64, allocated: u64| (U256::from(allocated) << 64) | U256::from(exported);
    let entry = U256::from_be_bytes(keccak256(&(17_u64, 4_u64).abi_encode()).0);
    match h {
        1 => {
            assert_eq!(codes.len(), 0);
            assert!(!slots.contains_key(&U256::from(5)));
            assert_eq!(slots[&U256::from(3)].last(), Some(&(18, cursor(16, 17))));
            let (index, length) = *slots[&entry].last().unwrap();
            assert_eq!(index, 17);
            let size = length.to::<usize>() / 2;
            assert!(size >= 32 && length == U256::from(size * 2 + 1));
            let base = U256::from_be_bytes(keccak256(&entry.to_be_bytes::<32>()).0);
            for offset in 0..size.div_ceil(32) {
                let value = slots
                    .get(&(base + U256::from(offset)))
                    .map_or(U256::ZERO, |writes| {
                        let &(index, value) = writes.last().unwrap();
                        assert_eq!(index, 17);
                        value
                    });
                backlog.extend(value.to_be_bytes::<32>());
            }
            backlog.truncate(size);
            let item = decode_hub_item(backlog, 3).unwrap();
            assert_eq!((item.sequence, item.enqueued, item.amount), (17, 1, 1));
        }
        4 => {
            assert_eq!(codes.len(), 1);
            let change = rlp_list(codes[0]);
            assert_eq!(decode_exact::<u64>(change[0]).unwrap(), 0);
            assert_eq!(keccak256(rlp_bytes(change[1])).0, final_code);
            assert_eq!(slots[&U256::from(5)], [(0, U256::from(2))]);
            assert_eq!(
                slots[&U256::from(6)],
                [(
                    0,
                    U256::from_be_bytes(keccak256(b"METIS_HUB_LAYOUT_KEY_REVEAL").0)
                )]
            );
            assert_eq!(
                slots[&U256::from(3)],
                [(1, cursor(16, 18)), (2, cursor(18, 18))]
            );
            assert_eq!(slots[&entry], [(2, U256::ZERO)]);
        }
        5 => {
            assert_eq!(codes.len(), 0);
            assert!(slots.is_empty());
        }
        _ => unreachable!(),
    }
}

#[test]
fn request_histories() {
    let manifest: Value =
        serde_json::from_str(include_str!("../../../../spec/genesis/manifest.json")).unwrap();
    let rows: Vec<Value> = serde_json::from_str(include_str!(
        "../../../../spec/testvectors/genesis_state.json"
    ))
    .unwrap();
    let profile: Value =
        serde_json::from_str(include_str!("../../../../genesis/profile.json")).unwrap();
    let hub = bytes(&profile["SystemAddresses"]["L2RequestHub"]);
    let genesis: Value =
        serde_json::from_str(include_str!("../../../../spec/genesis/commitments.json")).unwrap();
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors/requests");
    let mut files: Vec<_> = std::fs::read_dir(dir)
        .unwrap()
        .map(|entry| entry.unwrap().path())
        .filter(|p| p.to_str().unwrap().ends_with(".json.gz"))
        .collect();
    files.sort();
    const DEFERRED_HUB_HISTORY: &str = "TestDeferredHubUpgrades.json.gz";
    const PRINCIPAL_ORDER: &str = "TestPrincipalRequestOrder.json.gz";
    let qualification_histories = [
        ("TestPermanentSequencers.json.gz", 1),
        ("TestPermanentSequencersNoReveal.json.gz", 2),
        ("TestPermanentSequencersInvalidPayload.json.gz", 3),
    ];
    let required_lengths = [
        (DEFERRED_HUB_HISTORY, 5),
        (PRINCIPAL_ORDER, 5),
        ("TestOperatorRotation.json.gz", 4),
        ("TestConsecutiveKeyRotations.json.gz", 2),
        ("TestInvalidKeyReveal.json.gz", 5),
        ("TestRejectedKeyRevealReplay.json.gz", 3),
        ("TestKeyRevealAutomaticCancellation.json.gz", 5),
        ("TestKeyRevealPendingCapacity.json.gz", 3),
        ("TestKeyRevealExpiry.json.gz", 6),
        ("TestSeededKeyRevealDifferential.json.gz", 8),
        ("TestMaximumKeyRevealExpiryWork.json.gz", 4),
        ("TestKeyRevealFeeLifecycle.json.gz", 3),
        ("TestKeyRevealDAFeeBeforeAdmission.json.gz", 2),
        ("TestKeyRevealEscrowCoinbase.json.gz", 3),
        ("TestMaximumKeyRevealFeeWork.json.gz", 2),
        ("TestAllKeyRevealFeeRefunds.json.gz", 1),
        ("TestKeyRevealPricingAfterConsensusOnly.json.gz", 3),
        ("TestRequestAuthorityAndExit.json.gz", 4),
        ("TestRightToHistoricalReward.json.gz", 9),
        ("TestNativePayments.json.gz", 3),
        ("TestRaisedBidClaim.json.gz", 2),
        ("TestRecommittedBeneficiary.json.gz", 2),
        ("TestFullPaymentPrefix.json.gz", 5),
        ("TestFullBlockSystemWork.json.gz", 5),
        ("TestMaximumEvidenceRecord.json.gz", 3),
        ("TestMaximumRecoveryRecords.json.gz", 6),
        ("TestExecutionGovernance.json.gz", 5),
        ("TestPrincipalMaturityOrder.json.gz", 7),
        ("TestSlashAndRestore.json.gz", 6),
    ];
    for required in qualification_histories
        .iter()
        .map(|(name, _)| name)
        .chain(required_lengths.iter().map(|(name, _)| name))
    {
        assert!(
            files.iter().any(|p| p.file_name().unwrap() == *required),
            "missing {required}"
        );
    }
    assert_eq!(
        manifest["ExecutionProfileID"],
        profile["ExecutionProfileID"]
    );
    let execution_config: metis_protocol::execution_config::ExecutionConfig =
        serde_json::from_value(profile["ExecutionConfig"].clone()).unwrap();
    let execution_config_root = execution_config.tree_hash_root().0;
    let domain = BlockIDDomain(Hash(bytes(&profile["BlockIDDomain"]).try_into().unwrap()));
    let code: Vec<Root> = profile["HubCodeHashes"]
        .as_array()
        .unwrap()
        .iter()
        .map(|v| bytes(v).try_into().unwrap())
        .collect();
    for file in files {
        let mut seeded_slots = BTreeMap::new();
        let mut seeded_balances = BTreeMap::new();
        let name = file.file_name().unwrap().to_str().unwrap();
        let res = Command::new("gzip").arg("-dc").arg(&file).output().unwrap();
        assert!(res.status.success(), "{name}");
        let history: Value = serde_json::from_slice(&res.stdout).unwrap();
        let heights: [u64; 2] = serde_json::from_value(history["HubUpgrades"].clone()).unwrap();
        let anchor = &history["Genesis"];
        if heights == [0, 0] {
            assert_eq!(anchor, &genesis);
        } else {
            assert!(0 < heights[0] && heights[0] < heights[1]);
        }
        let stage_at = |h: u64| {
            heights
                .iter()
                .filter(|&&activation| activation <= h)
                .count()
        };
        let profile_at = |key: &str, h: u64| -> Root {
            let final_id = bytes(&profile[key]);
            let stage = stage_at(h);
            if stage == 2 {
                final_id.try_into().unwrap()
            } else {
                keccak256(&[final_id.as_slice(), &code[stage]].concat()).0
            }
        };
        let mut model = Model::new(&manifest, &profile);
        let mut gas_limit = model.execution[0];
        let mut native_parent: Root = bytes(&genesis["ConsensusStateRoot"]).try_into().unwrap();
        assert_eq!(
            native_parent.as_slice(),
            bytes(&anchor["ConsensusStateRoot"]),
            "{name} consensus state root at Genesis"
        );
        let mut initial = NativeTree::new(bytes(&manifest["Instance"]), &rows);
        model.sync(&mut initial);
        assert_eq!(initial.root(), native_parent, "{name} Genesis ledger");
        let mut e = history["ExecutionGenesis"].as_u64().unwrap_or(0);
        let mut el_hash: Root = bytes(&anchor["ExecutionBlockHash"]).try_into().unwrap();
        let mut el_root: Root = bytes(&anchor["ExecutionStateRoot"]).try_into().unwrap();
        let genesis_header = container(&[
            bytes(&manifest["Instance"]).try_into().unwrap(),
            profile_at("ProtocolProfileID", 0),
            profile_at("ExecutionProfileID", 0),
            fixed(&heights.map(u64::to_le_bytes).concat()),
            container(&code),
            [0; 32],
            e.tree_hash_root().0,
            manifest["ChainID"].as_u64().unwrap().tree_hash_root().0,
            native_parent,
            el_hash,
            execution_config_root,
        ]);
        let mut parent = derive_block_id(HeaderRoot(Hash(genesis_header)), domain)
            .0
            .0;
        assert_eq!(
            parent.as_slice(),
            bytes(&anchor["GenesisBlockID"]),
            "{name} Genesis BlockID"
        );
        let deferred = name == DEFERRED_HUB_HISTORY;
        let mut backlog = Vec::new();
        let mut exit_owner_balance = None;
        let steps = history["Steps"].as_array().unwrap();
        assert!(!steps.is_empty(), "{name}");
        let qualification_kind = qualification_histories
            .iter()
            .find(|(file, _)| *file == name)
            .map(|(_, kind)| *kind);
        if let Some(kind) = qualification_kind {
            assert_eq!(steps.len(), if kind == 1 { 8 } else { 7 });
        }
        if let Some((_, length)) = required_lengths.iter().find(|(file, _)| *file == name) {
            assert_eq!(steps.len(), *length, "{name}");
        }
        if deferred {
            assert_eq!(heights, [2, 3]);
        }
        for (i, data) in steps.iter().enumerate() {
            let mut r = ReplayRecord::from_ssz_bytes(&bytes(&data["Record"])).unwrap();
            let h = i as u64 + 1;
            assert_eq!(
                (r.open.height, r.header.height, r.open.parent.h),
                (h, h, h - 1)
            );
            assert_eq!(r.open.protocol_profile, profile_at("ProtocolProfileID", h));
            assert_eq!(
                r.open.execution_profile,
                profile_at("ExecutionProfileID", h)
            );
            assert_eq!(r.open.parent.consensus_root, native_parent);
            assert_eq!(r.body.tree_hash_root().0, r.header.body_root);
            native_parent = r.header.consensus_root;
            assert_eq!(r.open.parent.block_id, parent);
            assert_eq!(r.header.parent_id, parent);
            assert_eq!(r.open.parent.execution_hash, el_hash);
            assert_eq!(r.open.parent.execution_root, el_root);
            assert_eq!(r.open.instance.as_slice(), bytes(&manifest["Instance"]));
            assert_eq!(r.header.network_id, r.open.instance);
            let hdr = bytes(&data["Header"]);
            let header = rlp_list(&hdr);
            assert_eq!(r.open.parent.e, e);
            assert_eq!(r.open.max_candidate_bytes, model.execution[2]);
            if r.header.kind == 1 {
                gas_limit = model.execution[0].min(gas_limit + gas_limit / 1024 - 1)
            }
            assert_eq!(decode_exact::<u64>(header[9]).unwrap(), gas_limit);
            if r.header.kind == 1 {
                assert_eq!(decode_exact::<u64>(header[22]).unwrap(), h);
                e += 1;
                assert_eq!(rlp_bytes(header[0]), el_hash);
                assert_eq!(rlp_bytes(header[19]), parent);
                el_hash = r.winner.bid.execution_hash;
                el_root = rlp_bytes(header[3]).try_into().unwrap();
            } else if i > 0 {
                assert_eq!(data["Withdrawals"], steps[i - 1]["Withdrawals"]);
            } else {
                assert!(data["Withdrawals"].as_array().unwrap().is_empty());
            }
            assert_eq!(decode_exact::<u64>(header[8]).unwrap(), e);
            assert_eq!(r.header.execution_hash, el_hash);
            assert_eq!(r.body.execution_hash, el_hash);
            assert_eq!(
                r.winner.bid.payload,
                payload_commitment(Hash(r.winner.bid.auction_id), r.winner.descriptor, &[]).0
            );
            assert_eq!(r.body.payload, r.winner.bid.payload);
            for m in &mut model.entities {
                m.qualify(model.min)
            }
            let bidder_key = |bid: &Bid| -> Result<&[u8], &'static str> {
                let m = &model.entities[usize::try_from(bid.sequencer_index).unwrap() - 1];
                assert!(
                    m.permitted
                        && !m.exiting
                        && !m.restricted
                        && bid.amount <= model.max
                        && m.active
                            .checked_sub(model.min)
                            .is_some_and(|excess| bid.amount <= excess)
                );
                check_jail(r.open.open_time, m.jail)?;
                Ok(&m.key)
            };
            if name == "TestOperatorRotation.json.gz" && h == 3 {
                let retired =
                    metis_protocol::normal::Signature::new(bytes(&data["RetiredBidSignature"]))
                        .unwrap();
                let (bid, sig) = (&r.winner.bid, &mut r.winner.signature);
                assert_eq!(bid.sequencer_index, 1);
                signature(
                    b"METIS_BID_SIGN",
                    bid.tree_hash_root().0,
                    &retired,
                    &bytes(&manifest["Sequencers"][0]["Key"]),
                );
                let original = std::mem::replace(sig, retired);
                assert_eq!(verify_winner(&r, bidder_key), Err("wrong Bid signer"));
                r.winner.signature = original;
                let retired = bytes(&data["RetiredResultSignature"]);
                signature(
                    b"METIS_BLOCK_SIGN",
                    r.header.tree_hash_root().0,
                    &retired,
                    &bytes(&manifest["Validator"]["Key"]),
                );
                assert!(!super::signing::verifies(
                    b"METIS_BLOCK_SIGN",
                    r.header.tree_hash_root().0,
                    &retired,
                    &model.validator
                ));
            }
            if name == "TestMaximumRecoveryRecords.json.gz" && h == 6 {
                r.winner.descriptor.original_length += 1;
                assert_eq!(
                    verify_winner(&r, bidder_key),
                    Err("invalid candidate descriptor length")
                );
                r.winner.descriptor.original_length -= 1;
            }
            verify_winner(&r, bidder_key).unwrap();
            signature(
                b"METIS_BLOCK_SIGN",
                r.header.tree_hash_root().0,
                &r.signature,
                &model.validator,
            );
            assert_eq!(r.body.open_root, r.open.tree_hash_root().0);
            assert_eq!(r.body.selection_root, r.selection.id());
            assert_eq!(keccak256(&hdr).0, el_hash);
            if name == "TestNativePayments.json.gz" {
                verify_refunds(
                    data,
                    &header,
                    &r,
                    &bytes(&profile["SystemAddresses"]["L2DepositEscrow"]),
                );
            }
            let requests: Vec<_> = data["Requests"]
                .as_array()
                .into_iter()
                .flatten()
                .map(bytes)
                .collect();
            let mut outer = Sha256::new();
            for req in &requests {
                outer.update(Sha256::digest(req));
            }
            assert_eq!(&outer.finalize()[..], rlp_bytes(header[20]));
            let frozen = model.entities.clone();
            let min = model.min;
            let delay = model.delay;
            let m = &mut model.entities[r.winner.bid.sequencer_index as usize - 1];
            match r.header.kind {
                1 => {
                    assert_eq!(
                        r.winner.descriptor,
                        ObjectDescriptor::new(1, 1, &r.original_input)
                    );
                    assert_eq!(
                        Input::from_ssz_bytes(&r.original_input).unwrap().bid_gwei,
                        r.winner.bid.amount
                    );
                    m.active -= r.winner.bid.amount;
                    if r.winner.bid.amount != 0 {
                        model.claims.entry((1, 0, model.beneficiary)).or_default().0 +=
                            U256::from(r.winner.bid.amount);
                    }
                    if model.reward > 0 && model.pool >= model.reward {
                        model.pool -= model.reward;
                        model
                            .claims
                            .entry((2, r.winner.bid.sequencer_index, m.beneficiary))
                            .or_default()
                            .0 += U256::from(model.reward);
                    }
                    model.penalty = 0;
                    model.withdraw(&r, &data["Withdrawals"], &header);
                    let mut batch = RequestBatch {
                        frozen: &frozen,
                        min,
                        delay,
                        timeout: model.timeout,
                        handed_over: vec![false; frozen.len()],
                    };
                    model.pending.retain(|seq, _| {
                        let record = &mut model.records[*seq as usize - 1];
                        if h >= record.expires_at_h {
                            record.status = 7;
                            false
                        } else {
                            true
                        }
                    });
                    let key_input = Input::from_ssz_bytes(&r.original_input).unwrap();
                    let reveals = &r.key_reveal_witnesses;
                    assert!(
                        key_input
                            .key_reveals
                            .iter()
                            .zip(reveals.iter())
                            .all(|(reference, sidecar)| reference == &sidecar.reveal)
                    );
                    assert!(requests.len() <= 2);
                    assert_eq!(
                        requests.iter().find(|v| v[0] == 0x72).map(|v| &v[1..]),
                        (!reveals.is_empty())
                            .then(|| key_input.key_reveal_request_bytes())
                            .as_deref()
                    );
                    for v in reveals.iter() {
                        let x = model
                            .pending
                            .remove(&v.reveal.sequence)
                            .expect("reveal must follow pending request");
                        model.consume(&r, x, &hub, &mut batch, Some(v)).unwrap();
                    }
                    for req in &requests {
                        if req[0] == 0x72 {
                            continue;
                        }
                        assert_eq!(req[0], 0x70);
                        let list = decode_hub_prefix(&req[1..]).unwrap();
                        assert!(!list.is_empty());
                        for raw in list {
                            let x = decode_hub_item(&raw, heights[1]).unwrap();
                            if qualification_kind.is_some() && (17..=23).contains(&x.sequence) {
                                let (family, values) = [
                                    (2, [1, 200, 1, 0, 0]),
                                    (2, [2, 200, 1, 0, 0]),
                                    (2, [3, 200, 4, 0, 0]),
                                    (2, [25000, 200, 1, 0, 0]),
                                    (2, [1, 200, 1, 0, 0]),
                                    (2, [1, 200, 2, 0, 0]),
                                    (3, [0, i64::MAX as u64 + 1, 0, 0, 0]),
                                ][x.sequence as usize - 17];
                                assert_eq!((x.kind, x.entity, x.values), (6, family, values));
                            }
                            if deferred && h == 4 {
                                match x.sequence {
                                    17 => {
                                        assert_eq!(raw.as_ref(), backlog.as_slice());
                                        assert_eq!((x.enqueued, x.amount), (1, 1));
                                    }
                                    18 => assert_eq!((x.enqueued, x.amount), (4, 2)),
                                    _ => panic!("unexpected request after upgrade"),
                                }
                                let wrong_activation = if x.sequence == 17 { 1 } else { 5 };
                                assert_eq!(
                                    decode_hub_item(&raw, wrong_activation).err(),
                                    Some("request Schema differs from enqueue profile")
                                );
                            }
                            if name == PRINCIPAL_ORDER && h == 3 && x.sequence >= 5 {
                                let (kind, entity, amount, active, pending, exiting) = [
                                    (2, 3, 150, 600, 0, false),
                                    (0, 3, 100, 450, 150, true),
                                    (0, 4, 100, 600, 0, false),
                                    (2, 4, 150, 700, 0, false),
                                ][x.sequence as usize - 5];
                                assert_eq!(
                                    (x.kind, x.entity, x.amount, x.enqueued),
                                    (kind, entity, amount, 3)
                                );
                                let member = &model.entities[entity as usize - 1];
                                assert_eq!((batch.min, model.min), (500, 400));
                                assert!(
                                    member.qualified
                                        && member.permitted
                                        && (member.owner == x.applicant.0.0) == (kind == 2)
                                );
                                assert_eq!(
                                    (member.active, member.pending, member.exiting),
                                    (active, pending, exiting)
                                );
                            }
                            model.consume(&r, x, &hub, &mut batch, None).unwrap();
                            if deferred && h == 4 && model.records.len() == 18 {
                                let duplicate = decode_hub_item(&backlog, heights[1]).unwrap();
                                assert_eq!(
                                    model.consume(&r, duplicate, &hub, &mut batch, None),
                                    Err("hub request sequence mismatch")
                                );
                            }
                        }
                    }
                }
                2 => m.jail = r.header.time + model.jail,
                3 => {
                    m.active -= model.slash;
                    model.penalty += model.slash;
                    m.restricted = true;
                    m.qualify(min)
                }
                _ => panic!("unknown result"),
            }
            if name == "TestSeededKeyRevealDifferential.json.gz" && r.header.kind == 1 {
                let escrow = bytes(&profile["SystemAddresses"]["L2DepositEscrow"]);
                compare_seeded_fields(
                    &model,
                    data,
                    &header,
                    &escrow,
                    &r.open.instance,
                    &mut seeded_slots,
                    &mut seeded_balances,
                );
            }
            if name == "TestInvalidKeyReveal.json.gz" && h == 2 {
                assert_eq!((r.header.kind, r.body.predicate), (1, 0));
                assert!(
                    Input::from_ssz_bytes(&r.original_input)
                        .unwrap()
                        .key_reveals
                        .is_empty()
                );
                assert!(requests.is_empty());
                assert_eq!(model.pending.len(), 16);
                assert_eq!(model.penalty, 0);
            }
            if name == "TestInvalidKeyReveal.json.gz" && h == 3 {
                assert_eq!(
                    (
                        r.header.kind,
                        r.body.predicate,
                        r.winner.bid.sequencer_index
                    ),
                    (3, 3, 2)
                );
                assert_eq!(r.original_input.len(), 1 << 20);
                assert_eq!(
                    r.winner.descriptor,
                    ObjectDescriptor::new(1, 1, &r.original_input)
                );
                let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                assert_eq!(input.key_reveals.len(), 16);
                assert_eq!(model.pending.len(), 16);
                for (i, (reference, reveal)) in input
                    .key_reveals
                    .iter()
                    .zip(r.key_reveal_witnesses.iter())
                    .enumerate()
                {
                    assert_eq!(reference, &reveal.reveal);
                    assert_eq!(reference.sequence, i as u64 + 1);
                    let request = &model.pending[&reference.sequence];
                    let id = tagged(
                        b"METIS_KEY_ID",
                        &[
                            &r.header.network_id,
                            &1u16.to_le_bytes(),
                            &reveal.public_key,
                        ],
                    );
                    assert_eq!(id, request.keyId.0);
                    let digest = tagged(
                        b"METIS_OPERATOR_POP",
                        &[
                            &r.header.network_id,
                            &hub,
                            &reference.sequence.to_le_bytes(),
                            &id,
                        ],
                    );
                    assert_eq!(
                        super::signing::verify_native_signature(
                            &reveal.public_key,
                            &digest,
                            &reveal.proof
                        ),
                        i != 15
                    );
                }
            }
            if name == "TestInvalidKeyReveal.json.gz" && h == 4 {
                assert_eq!((r.header.kind, r.body.predicate), (1, 0));
                assert_eq!(
                    model.pending.keys().copied().collect::<Vec<_>>(),
                    (2..=16).collect::<Vec<_>>()
                );
                assert_eq!(model.penalty, 0);
            }
            if name == "TestInvalidKeyReveal.json.gz" && h == 5 {
                assert_eq!(
                    (
                        r.header.kind,
                        r.body.predicate,
                        r.winner.bid.sequencer_index
                    ),
                    (3, 3, 1)
                );
                let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                let original =
                    ReplayRecord::from_ssz_bytes(&bytes(&steps[i - 1]["Record"])).unwrap();
                let installed = Input::from_ssz_bytes(&original.original_input).unwrap();
                assert_eq!(
                    input.key_reveals.as_ssz_bytes(),
                    installed.key_reveals.as_ssz_bytes()
                );
                assert_eq!(model.records[0].status, 2);
                assert_eq!(model.pending.len(), 15);
                assert_eq!(model.penalty, model.slash);
            }
            if name == "TestRejectedKeyRevealReplay.json.gz" {
                match h {
                    1 => {
                        assert_eq!(
                            model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                            [5, 5]
                        );
                        assert_eq!(model.pending.len(), 2);
                    }
                    2 => {
                        let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                        assert_eq!(
                            input
                                .key_reveals
                                .iter()
                                .map(|v| v.sequence)
                                .collect::<Vec<_>>(),
                            [1, 2]
                        );
                        assert_eq!(
                            &r.key_reveal_witnesses[1].public_key[..],
                            &model.entities[2].key
                        );
                        assert_eq!(model.entities.len(), frozen.len() + 1);
                        assert_eq!(
                            (
                                r.header.kind,
                                r.body.predicate,
                                model.records[0].status,
                                model.records[1].status
                            ),
                            (1, 0, 2, 1)
                        );
                        assert!(model.pending.is_empty());
                        assert_eq!(model.penalty, 0);
                    }
                    3 => {
                        let original =
                            ReplayRecord::from_ssz_bytes(&bytes(&steps[i - 1]["Record"])).unwrap();
                        let rejected = Input::from_ssz_bytes(&r.original_input).unwrap();
                        let previous = Input::from_ssz_bytes(&original.original_input).unwrap();
                        assert_eq!(&rejected.key_reveals[..], &previous.key_reveals[1..]);
                        assert_eq!(
                            (
                                r.header.kind,
                                r.body.predicate,
                                r.winner.bid.sequencer_index
                            ),
                            (3, 3, 2)
                        );
                        assert_eq!(model.records[1].status, 1);
                        assert!(model.pending.is_empty());
                        assert_eq!(model.penalty, model.slash);
                    }
                    _ => unreachable!(),
                }
            }
            if r.header.kind == 3
                && (qualification_kind == Some(3) || name == "TestSlashAndRestore.json.gz")
            {
                assert_eq!(r.body.predicate, 1);
                assert_eq!(&r.original_input[..], &[0xff]);
                assert_eq!(
                    r.winner.descriptor,
                    ObjectDescriptor::new(1, 1, &r.original_input)
                );
                assert_eq!(
                    Input::from_ssz_bytes(&r.original_input).unwrap_err(),
                    ssz::DecodeError::InvalidByteLength {
                        len: 1,
                        expected: 8
                    }
                );
            }
            if name == "TestMaximumRecoveryRecords.json.gz" {
                let expected: Vec<Root> = data["AuthStatementRoots"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|root| bytes(root).try_into().unwrap())
                    .collect();
                assert_eq!(r.replay_inputs().auth_roots(domain).unwrap(), expected);
            }
            if name == "TestMaximumRecoveryRecords.json.gz" && matches!(h, 3 | 4 | 6) {
                let (kind, size, payload) = match h {
                    3 => (1, 948157, 936584),
                    4 => (2, 11573, 0),
                    _ => (3, 1060149, 1048576),
                };
                assert_eq!(
                    (
                        r.header.kind,
                        r.as_ssz_bytes().len(),
                        r.original_input.len()
                    ),
                    (kind, size, payload)
                );
                assert!(r.body.decision_window_start > r.selection.reveal_deadline + 1);
                let deadline = verify_decision_window(&r).unwrap();
                if kind == 2 {
                    assert!(r.header.time >= deadline);
                }
            }
            if (name == "TestMaximumEvidenceRecord.json.gz" && h == 3)
                || (name == "TestMaximumRecoveryRecords.json.gz" && h == 6)
            {
                assert_eq!(r.header.kind, 3);
                assert_eq!(r.body.predicate, 1);
                assert_eq!(r.original_input.len(), 1 << 20);
                assert_eq!(
                    r.winner.descriptor,
                    ObjectDescriptor::new(1, 1, &r.original_input)
                );
                assert_eq!(
                    Input::from_ssz_bytes(&r.original_input).unwrap_err(),
                    ssz::DecodeError::OffsetOutOfBounds(u32::MAX as usize)
                );
            }
            if name == "TestSlashAndRestore.json.gz" {
                let (kind, index, bond, minimum, restricted, exiting, penalty) = [
                    (1, 0, 20999, 20000, false, false, 0),
                    (3, 1, 20000, 20000, true, false, 1000),
                    (1, 1, 20000, 19999, false, false, 0),
                    (3, 0, 19998, 19999, true, true, 1000),
                    (1, 0, 19998, 19000, true, true, 0),
                    (1, 0, 19998, 19000, true, true, 0),
                ][i];
                let member = &model.entities[index];
                assert!(member.permitted && member.qualified && !member.exited);
                assert_eq!(
                    (
                        r.header.kind,
                        member.active,
                        model.min,
                        member.restricted,
                        member.exiting,
                        model.penalty
                    ),
                    (kind, bond, minimum, restricted, exiting, penalty)
                );
                if h >= 3 {
                    assert_eq!((model.records[1].status, model.records[2].status), (2, 1));
                }
                if h >= 5 {
                    assert_eq!(
                        (r.winner.bid.sequencer_index, model.records[4].status),
                        (2, 1)
                    );
                }
                if h == 6 {
                    assert_eq!(model.records[6].status, 1);
                }
            }
            if name == "TestPrincipalMaturityOrder.json.gz" && h >= 3 {
                let late = model.records[1].mature;
                let early = model.records[3].mature;
                assert!(early < late);
                if h >= 4 {
                    let writes: &[(u64, u64)] = match h {
                        5 => &[(1, 7)],
                        7 => &[(1, 18)],
                        _ => &[],
                    };
                    assert_gwei_writes(
                        &verified_access_list(data, &header),
                        &model.records[3].to,
                        writes,
                        h,
                    );
                }
                let (heap, queue, paid, early_status, late_status): (_, &[u64], _, _, _) = [
                    (2, &[][..], 0, 3, 3),
                    (1, &[4][..], 0, 3, 3),
                    (1, &[][..], 1, 4, 3),
                    (0, &[2][..], 1, 4, 3),
                    (0, &[][..], 2, 4, 4),
                ][i - 2];
                assert_eq!(model.heap.len(), heap);
                assert!(model.queue.iter().copied().eq(queue.iter().copied()));
                assert_eq!(
                    (model.paid, model.records[3].status, model.records[1].status),
                    (paid, early_status, late_status)
                );
                if h == 4 {
                    assert_eq!(r.open.execution_time, early);
                }
                if h == 5 {
                    assert_eq!(r.open.execution_time, late - 1);
                }
            }
            if deferred {
                let (kind, el_height, consumed, pool) = [
                    (1, 1, 16, 47),
                    (2, 1, 16, 47),
                    (2, 1, 16, 47),
                    (1, 2, 18, 49),
                    (1, 3, 18, 48),
                ][i];
                assert_eq!(
                    (r.header.kind, e, model.records.len(), model.pool),
                    (kind, el_height, consumed, pool)
                );
                assert!(model.records.iter().all(|r| r.status == 2));
                if kind == 1 {
                    verify_hub_upgrade_writes(
                        &verified_access_list(data, &header),
                        &hub,
                        h,
                        code[2],
                        &mut backlog,
                    );
                } else {
                    assert_eq!(data["Header"], steps[0]["Header"]);
                    assert_eq!(data["Requests"], steps[0]["Requests"]);
                }
            }
            if let Some(kind) = qualification_kind {
                // Each row pins the outcome, committed successor minimum and number of
                // dispositions after the 16 creation requests.
                let (expected_kind, expected_min, end) = [
                    (1, manifest["MinBondGwei"].as_u64().unwrap(), 0),
                    (1, manifest["MinBondGwei"].as_u64().unwrap(), 0),
                    (1, 2, 3),
                    (1, 1, 7),
                    (kind, 1, 7),
                    (1, 2, 8),
                    if kind == 1 { (1, 1, 9) } else { (kind, 2, 8) },
                    (1, 1, 11),
                ][i];
                assert_eq!(r.header.kind, expected_kind);
                match expected_kind {
                    2 => {
                        assert!(r.original_input.is_empty());
                        assert!(r.header.time >= r.selection.reveal_deadline);
                        assert_eq!(r.body.predicate, 0);
                    }
                    3 => {}
                    _ => assert_eq!(r.body.predicate, 0),
                }
                assert_eq!(model.min, expected_min);
                if h >= 3 {
                    assert_eq!((model.max, model.slash), (200, 1));
                }
                assert_eq!(model.entities.len(), if h == 1 { 2 } else { 16 });
                assert!(model.entities[..2].iter().all(|m| !m.exiting));
                for m in &model.entities[2..] {
                    assert_eq!((m.created, m.active, m.permitted), (2, 1, true));
                    assert_eq!((m.qualified, m.exiting, m.exited), (h >= 5, h >= 7, false));
                }
                let statuses: Vec<_> = model.records[16..].iter().map(|r| r.status).collect();
                let expected = [2, 2, 1, 2, 2, 1, 1, 2, 2, 1, 2];
                assert_eq!(statuses, expected[..end]);
            }
            match (name, h) {
                (PRINCIPAL_ORDER, 1) => {
                    assert_eq!(model.entities.len(), 2);
                    assert!(model.records.iter().all(|r| r.status == 5));
                }
                (PRINCIPAL_ORDER, _) => {
                    assert_eq!((r.header.kind, e), (1, h));
                    let h = h - 1;
                    assert_eq!(model.min, if h == 1 { 500 } else { 400 });
                    let statuses: Vec<_> = model.records.iter().map(|r| r.status).collect();
                    assert_eq!(
                        statuses,
                        match h {
                            1 => &[2, 2, 2][..],
                            2 | 3 => &[2, 2, 2, 2, 3, 1, 2, 3],
                            4 => &[2, 2, 2, 2, 4, 1, 2, 4],
                            _ => unreachable!(),
                        }
                    );
                    assert_eq!(model.entities.len(), 4);
                    for (offset, member) in model.entities[2..].iter().enumerate() {
                        assert_eq!(
                            (member.created, member.permitted, member.exited),
                            (2, true, false)
                        );
                        assert_eq!(
                            (member.qualified, member.exiting),
                            (h >= 2, h >= 2 && offset == 0)
                        );
                        let active = if h == 1 { 600 } else { [450, 550][offset] };
                        let pending = if matches!(h, 2 | 3) { 150 } else { 0 };
                        assert_eq!((member.active, member.pending), (active, pending));
                    }
                    if h >= 2 {
                        let escrow = bytes(&profile["SystemAddresses"]["L2DepositEscrow"]);
                        let bal = verified_access_list(data, &header);
                        let refund = &model.records[5].to;
                        let principal = &model.records[4].to;
                        assert_eq!(refund, &model.records[6].to);
                        assert_eq!(principal, &model.records[7].to);
                        assert_ne!(refund, principal);
                        let (escrow_writes, refund_writes, principal_writes): (&[_], &[_], &[_]) =
                            match h {
                                2 => (&[(3, 100), (4, 200), (6, 100)], &[], &[]),
                                3 => (&[(2, 0)], &[(2, 100)], &[]),
                                4 => (&[], &[], &[(1, 300)]),
                                _ => unreachable!(),
                            };
                        for (address, writes) in [
                            (escrow.as_slice(), escrow_writes),
                            (refund, refund_writes),
                            (principal, principal_writes),
                        ] {
                            assert_gwei_writes(&bal, address, writes, h);
                        }
                        if h == 3 {
                            assert_eq!(model.queue, [5, 8]);
                            verify_refund_receipts(
                                data,
                                &header,
                                &r,
                                &escrow,
                                &[0, 1],
                                &[(0, 7), (1, 6)],
                            );
                        }
                    }
                }
                ("TestOperatorRotation.json.gz", 1) => {
                    assert_eq!(model.entities.len(), 2);
                    assert_eq!(
                        model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                        [5, 1, 5, 1, 5, 1, 1]
                    );
                }
                ("TestOperatorRotation.json.gz", 2) => {
                    let statuses: Vec<_> = model.records.iter().map(|r| r.status).collect();
                    assert_eq!(statuses, [2, 1, 2, 1, 2, 1, 1]);
                    assert_ne!(model.validator, bytes(&manifest["Validator"]["Key"]));
                    assert_ne!(
                        model.entities[0].key,
                        bytes(&manifest["Sequencers"][0]["Key"])
                    );
                    assert!(model.entities[0].permitted);
                    assert_eq!(model.entities.len(), 3);
                    let created = &model.entities[2];
                    assert_eq!((model.records[4].entity, model.records[5].entity), (3, 0));
                    assert_eq!(
                        (created.owner, created.beneficiary),
                        (model.records[4].caller, model.records[4].caller)
                    );
                    assert_eq!(
                        (created.created, created.permitted, created.active),
                        (2, true, 2000)
                    );
                }
                ("TestOperatorRotation.json.gz", 3 | 4) => {
                    let created = &model.entities[2];
                    assert!(created.permitted);
                    let payout_update = &model.records[9];
                    assert_eq!((payout_update.kind, payout_update.status), (7, 2));
                    assert_eq!(payout_update.to, model.beneficiary);
                    assert_eq!(created.beneficiary, model.records[7].to);
                    assert_eq!(
                        (r.winner.bid.sequencer_index, created.active),
                        if h == 3 { (1, 2000) } else { (3, 1998) }
                    );
                }
                ("TestConsecutiveKeyRotations.json.gz", 1) => {
                    assert_eq!(
                        model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                        [5, 1, 5, 1]
                    );
                    assert_eq!(model.pending.keys().copied().collect::<Vec<_>>(), [1, 3]);
                }
                ("TestConsecutiveKeyRotations.json.gz", 2) => {
                    assert_eq!(
                        model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                        [2, 1, 2, 1, 5, 2]
                    );
                    assert_eq!(model.pending.keys().copied().collect::<Vec<_>>(), [5]);
                    assert_eq!(model.beneficiary, model.records[5].to);
                    assert_eq!(&model.validator, &r.key_reveal_witnesses[0].public_key[..]);
                    assert_eq!(
                        &model.entities[0].key,
                        &r.key_reveal_witnesses[1].public_key[..]
                    );
                }
                (_, 2) if qualification_kind.is_some() => {
                    assert_eq!(model.entities.len(), 16);
                    assert_eq!(model.records.len(), 16);
                    for r in &model.records {
                        if r.seq <= 14 {
                            assert_eq!((r.status, r.entity), (2, r.seq + 2));
                        } else {
                            assert_eq!((r.status, r.entity), (1, 0));
                        }
                    }
                }
                ("TestRightToHistoricalReward.json.gz", 6..=9) => {
                    let m = &model.entities[0];
                    let statuses: Vec<_> = model.records[12..].iter().map(|r| r.status).collect();
                    let expected: &[u8] = &[2, 1, 2, 1, 1, 2, 1, 1, 2];
                    let count = [2, 5, 8, 9][(h - 6) as usize];
                    assert_eq!(statuses, &expected[..count]);
                    assert_eq!(
                        m.nomination,
                        match h {
                            6 => 13,
                            7 => 15,
                            _ => 0,
                        }
                    );
                    assert_eq!(
                        m.owner,
                        if h < 8 {
                            model.records[12].caller
                        } else {
                            model.records[12].to
                        }
                    );
                    assert_eq!(
                        m.beneficiary,
                        if h < 9 {
                            model.records[0].to
                        } else {
                            model.records[20].to
                        }
                    );
                }
                ("TestRequestAuthorityAndExit.json.gz", 2..=4) => {
                    assert_eq!((model.records[0].status, model.records[1].status), (2, 1));
                    let m = &model.entities[0];
                    let record = &model.records[6];
                    assert_eq!(
                        (record.amount, record.to, record.entity),
                        (20999, m.owner, 1)
                    );
                    assert!(m.exiting);
                    assert_eq!(
                        (m.exited, m.active, m.pending, record.status),
                        if h < 4 {
                            (false, 0, 20999, 3)
                        } else {
                            (true, 0, 0, 4)
                        }
                    );
                    let writes = balance_changes(&verified_access_list(data, &header), &m.owner);
                    match h {
                        2 => exit_owner_balance = Some(writes.last().unwrap().1),
                        3 => assert!(writes.is_empty()),
                        4 => assert_eq!(
                            writes,
                            [(
                                1,
                                exit_owner_balance.unwrap() + U256::from(20999_u64 * 1_000_000_000)
                            )]
                        ),
                        _ => unreachable!(),
                    }
                }
                ("TestKeyRevealFeeLifecycle.json.gz", _) => {
                    let want: &[_] = if h == 1 { &[5, 5] } else { &[2, 6, 2] };
                    assert_eq!(
                        model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                        want
                    );
                    assert_eq!(model.pending.len(), if h == 1 { 2 } else { 0 });
                }
                ("TestKeyRevealAutomaticCancellation.json.gz", _) => {
                    let want: &[_] = match h {
                        1 => &[5, 2],
                        2 => &[6, 2, 2],
                        3 => &[6, 2, 2, 5],
                        4 | 5 => &[6, 2, 2, 6, 1, 2],
                        _ => unreachable!(),
                    };
                    assert_eq!(
                        model
                            .records
                            .iter()
                            .map(|record| record.status)
                            .collect::<Vec<_>>(),
                        want
                    );
                    assert_eq!(model.pending.len(), usize::from(h == 1 || h == 3));
                }
                ("TestAllKeyRevealFeeRefunds.json.gz", _) => {
                    assert_eq!(model.records.len(), 16);
                    assert!(model.records.iter().all(|record| record.status == 2));
                    assert!(model.pending.is_empty());
                }
                ("TestKeyRevealExpiry.json.gz", 2..=6) => {
                    let rotation = &model.records[1];
                    assert_eq!((rotation.pending_since_h, rotation.expires_at_h), (1, 257));
                    assert_eq!(rotation.status, if h < 5 { 5 } else { 2 });
                    let creation = &model.records[3];
                    assert_eq!((creation.pending_since_h, creation.expires_at_h), (2, 4));
                    assert_eq!(creation.status, if h < 5 { 5 } else { 7 });
                    assert_eq!(model.records[4].status, 2); // ConfigurePayout to OperationsVault
                    if h >= 5 {
                        assert_eq!(model.records[5].status, 6);
                        assert_eq!(model.records[6].status, 2);
                        assert!(model.pending.is_empty());
                    }
                    if h == 6 {
                        assert_eq!(
                            model.records[7..]
                                .iter()
                                .map(|r| r.status)
                                .collect::<Vec<_>>(),
                            [1, 1, 2, 2, 2, 1]
                        );
                        assert_eq!(model.timeout, i64::MAX as u64);
                    }
                }
                ("TestMaximumKeyRevealExpiryWork.json.gz", 4) => {
                    assert!(model.records[1..17].iter().all(|record| record.status == 7));
                    assert!(
                        model.records[17..33]
                            .iter()
                            .all(|record| record.status == 5)
                    );
                    assert_eq!(model.pending.len(), MAX_PENDING_KEY_REQUESTS);
                }
                ("TestKeyRevealPendingCapacity.json.gz", _) => {
                    let expected = match h {
                        1 => vec![5; 16],
                        2 => [vec![5; 16], vec![1]].concat(),
                        3 => [vec![2], vec![5; 15], vec![1, 5]].concat(),
                        _ => unreachable!(),
                    };
                    assert_eq!(
                        model
                            .records
                            .iter()
                            .map(|record| record.status)
                            .collect::<Vec<_>>(),
                        expected
                    );
                    assert_eq!(model.pending.len(), 16);
                }
                ("TestRightToHistoricalReward.json.gz", 2 | 3) => {
                    let reserved = &model.records[5];
                    let competing = &model.records[6];
                    assert_eq!(reserved.claim(), competing.claim());
                    assert_eq!(
                        (reserved.amount, competing.amount, competing.status),
                        (1, 1, 1)
                    );
                    let remaining = if h == 2 { U256::ONE } else { U256::ZERO };
                    assert_eq!(model.claims[&reserved.claim()], (remaining, remaining));
                    assert_eq!(reserved.status, if h == 2 { 3 } else { 4 });
                }
                ("TestRaisedBidClaim.json.gz", 1 | 2) => {
                    let claim = &model.records[0];
                    let (total, reserved, status) = if h == 1 { (12, 11, 3) } else { (2, 0, 4) };
                    assert_eq!(
                        model.claims[&claim.claim()],
                        (U256::from(total), U256::from(reserved))
                    );
                    assert_eq!((claim.amount, claim.status), (11, status));
                }
                ("TestFullBlockSystemWork.json.gz", 4) => {
                    let limit = profile["ExecutionParameters"]["TargetGasLimit"]
                        .as_u64()
                        .unwrap();
                    assert_eq!(decode_exact::<u64>(header[9]).unwrap(), limit);
                    assert_eq!(decode_exact::<u64>(header[10]).unwrap(), limit);
                    assert_eq!(
                        (model.records.len(), model.paid, model.penalty),
                        (48, 16, 0)
                    );
                    assert_eq!(model.entities.len(), 16);
                    assert!(
                        model.records[16..30]
                            .iter()
                            .chain(&model.records[32..48])
                            .all(|r| r.status == 2)
                    );
                    assert!(model.records[30..32].iter().all(|r| r.status == 1));
                }
                ("TestFullBlockSystemWork.json.gz", 5) => {
                    assert_eq!((model.records.len(), model.records[48].status), (49, 1));
                }
                ("TestFullPaymentPrefix.json.gz", 5) => {
                    assert_eq!(model.paid, 48);
                    assert!(model.queue.is_empty() && model.heap.is_empty());
                    assert!(model.records.iter().all(|r| r.status == 4));
                    assert_eq!(model.entities[0].pending, 0);
                }
                _ => {}
            }
            let mut tree = NativeTree::new(bytes(&manifest["Instance"]), &rows);
            model.sync(&mut tree);
            assert_eq!(
                tree.root(),
                r.header.consensus_root,
                "{name} H={}",
                r.header.height
            );
            parent = derive_block_id(HeaderRoot(Hash(r.header.tree_hash_root().0)), domain)
                .0
                .0;
        }
    }
}
