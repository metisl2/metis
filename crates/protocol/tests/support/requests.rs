// Independent native STF for the real Hub-export and payment histories.
use super::*;
use alloy_primitives::U256;
use alloy_sol_types::{SolType, SolValue, sol, sol_data};
use metis_protocol::key_reveal::KeyRevealSidecar;
use sha2::{Digest, Sha256};
use std::cmp::Reverse;
use std::collections::{BinaryHeap, VecDeque};

const MAX_PENDING_KEY_REQUESTS: usize = 64;

sol! {
    struct HubItem {
        uint64 enqueuedExecutionTime; bytes32 instance; uint64 sequence; uint64 enqueuedHeight; uint8 kind;
        uint64 entity; address applicant; address recipient; uint64 amount;
        uint64[5] values; address beneficiary; bytes32 keyId;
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

#[derive(Clone, Default)]
struct Entity {
    key: Vec<u8>,
    owner: Address,
    beneficiary: Address,
    permitted: bool,
    created: u64,
    active: u64,
    pending: u64,
    bid_balance: u64,
    jail: u64,
    restricted: bool,
    exiting: bool,
    exited: bool,
    nominee: Address,
    nomination: u64,
}
impl Entity {
    fn settle(&mut self) {
        self.exited = self.exiting && self.active | self.pending | self.bid_balance == 0;
    }
    fn recoverable(&self, minimum: u64) -> bool {
        !self.exiting && !self.restricted && self.permitted && self.active >= minimum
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
    reason: u8,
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
        bytes.push(self.reason);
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
            self.reason.tree_hash_root().0,
        ])
    }
}

struct RequestBatch<'a> {
    frozen: &'a [Entity],
    min: u64,
    delay: u64,
    timeout: u64,
    handed_over: Vec<bool>,
    auction: Vec<(usize, [u64; 5])>,
}

struct Model {
    pending: BTreeMap<u64, HubItem>,
    activated: BTreeMap<Root, u16>,
    entities: Vec<Entity>,
    last_index: Option<u64>,
    validator: Vec<u8>,
    beneficiary: Address,
    max_bond: u64,
    boost_bps: u64,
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
    fn new(m: &Value, execution: metis_protocol::native::ExecutionParameters) -> Self {
        let e = &m["Economics"];
        let d = &m["DA"];
        let members = m["Sequencers"].as_array().unwrap();
        Self {
            execution: [
                execution.target_gas_limit,
                execution.max_transactions,
                execution.max_candidate_bytes,
            ],
            pending: Default::default(),
            activated: Default::default(),
            last_index: members.len().checked_sub(1).map(|i| i as u64),
            entities: members
                .iter()
                .map(|s| Entity {
                    key: bytes(&s["Key"]),
                    owner: bytes(&s["Owner"]).try_into().unwrap(),
                    beneficiary: bytes(&s["Beneficiary"]).try_into().unwrap(),
                    active: s["BondGwei"].as_u64().unwrap(),
                    permitted: true,
                    bid_balance: s["BidBalanceGwei"].as_u64().unwrap(),
                    ..Default::default()
                })
                .collect(),
            validator: bytes(&m["Validator"]["Key"]),
            beneficiary: bytes(&m["Validator"]["Beneficiary"]).try_into().unwrap(),
            max_bond: m["MaxBondGwei"].as_u64().unwrap(),
            boost_bps: m["MaxBondBoostBPS"].as_u64().unwrap(),
            records: vec![],
            queue: Default::default(),
            heap: Default::default(),
            paid: 0,
            tail: 0,
            pool: m["RewardPoolGwei"].as_u64().unwrap(),
            penalty: 0,
            min: m["MinBondGwei"].as_u64().unwrap(),
            max: m["MaxBidGwei"].as_u64().unwrap(),
            slash: e["SlashBPS"].as_u64().unwrap(),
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
        tree.put(
            6,
            &[],
            fields(&[self.min, self.max, self.max_bond, self.boost_bps]),
        );
        tree.put(
            7,
            &[],
            fields(&[
                self.entities.iter().map(|m| m.active).sum(),
                self.pool,
                self.penalty,
                self.entities.iter().map(|m| m.pending).sum(),
                self.entities.iter().map(|m| m.bid_balance).sum(),
            ]),
        );
        tree.put(8, &[], fields(&[self.paid, self.tail, self.paid]));
        if let Some(last) = self.last_index {
            tree.put(10, &[], fields(&[last]));
        }
        let mut registered: Vec<u8> = self
            .entities
            .iter()
            .enumerate()
            .filter(|(_, m)| !m.exiting)
            .flat_map(|(i, _)| (i as u64).to_le_bytes())
            .collect();
        let count = registered.len() / 8;
        assert!(count <= 64);
        registered.resize(512, 0);
        tree.put(
            32,
            &[],
            container(&[fixed(&registered), (count as u64).tree_hash_root().0]),
        );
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
            let key = (i as u64).to_le_bytes();
            tree.put(31, &key_id(&m.key), fields(&[i as u64]));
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
            tree.put(5, &key, fields(&[m.active, m.pending, m.bid_balance]));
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
            assert!(record.enqueue < (r.body.context.parent.e + 1));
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
            assert!(matches!(record.kind, 2 | 17));
            let m = &mut self.entities[record.entity as usize];
            m.pending -= record.amount;
            m.settle();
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
            if at > r.body.context.execution_time {
                break;
            }
            self.heap.pop();
            assert!(matches!(self.records[seq as usize - 1].kind, 2 | 17));
            self.records[seq as usize - 1].position = self.tail;
            self.queue.push_back(seq);
            self.tail += 1;
            self.records[seq as usize - 1].enqueue = r.body.context.parent.e + 1;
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
        assert_eq!(x.instance.0, r.body.context.network_instance_id);
        assert!((1..=r.body.context.height).contains(&x.enqueuedHeight));
        assert!((1..=r.body.context.execution_time).contains(&x.enqueuedExecutionTime));
        assert_eq!(
            x.enqueuedHeight == r.body.context.height,
            x.enqueuedExecutionTime == r.body.context.execution_time
        );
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
        let idx = usize::try_from(x.entity).ok().filter(|&i| {
            batch
                .frozen
                .get(i)
                .is_some_and(|m| m.created < x.enqueuedHeight)
        });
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
        let bid_balance: u64 = self.entities.iter().map(|m| m.bid_balance).sum();
        let unpaid: u64 = self.entities.iter().map(|m| m.pending).sum();
        let recoverable = self.entities.iter().filter(|m| m.recoverable(min)).count();
        let full = self.entities.iter().filter(|m| !m.exiting).count() >= 64;
        let next_index = self.last_index.map_or(Some(0), |i| i.checked_add(1));
        let can_create = !full
            && next_index.is_some()
            && x.amount >= min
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
            0 | 16 => {
                assert_eq!(d.caller, d.to);
                if let Some(m) = m
                    && owner
                    && !m.exiting
                    && x.amount > 0
                {
                    let (balance, total) = if x.kind == 0 {
                        (&mut m.active, bond)
                    } else {
                        (&mut m.bid_balance, bid_balance)
                    };
                    if total.checked_add(x.amount).is_some() {
                        *balance += x.amount;
                        d.status = 2;
                    }
                }
            }
            1 => {
                assert_eq!((x.entity, d.to), (0, [0; 20]));
                assert!(x.amount > 0);
                self.pool = self
                    .pool
                    .checked_add(x.amount)
                    .ok_or("reward pool overflow")?;
                d.status = 2;
            }
            2 | 17 => {
                if let Some(m) = m
                    && owner
                    && d.to != [0; 20]
                    && x.amount > 0
                    && r.body.context.execution_time.checked_add(delay).is_some()
                    && (delay == 0 || self.heap.len() < i32::MAX as usize)
                    && unpaid.checked_add(x.amount).is_some()
                {
                    let balance = if x.kind == 2 {
                        &mut m.active
                    } else {
                        &mut m.bid_balance
                    };
                    if *balance >= x.amount {
                        *balance -= x.amount;
                        m.pending += x.amount;
                        d.status = 3;
                        d.mature = r.body.context.execution_time + delay;
                        if delay == 0 {
                            enqueue = true;
                        } else {
                            self.heap.push(Reverse((d.mature, x.sequence)))
                        }
                    }
                }
            }
            5 | 18 => {
                if let Some(m) = m
                    && !m.exiting
                    && (if x.kind == 5 { owner } else { m.active < min })
                {
                    m.exiting = true;
                    m.nominee = [0; 20];
                    m.nomination = 0;
                    m.settle();
                    d.status = 2;
                }
            }
            6 => {
                let v = x.values;
                match x.entity {
                    1 if v[2] > 0 && v[0] | v[1] != 0 && v[3] <= v[4] => {
                        self.da = v;
                        d.status = 2
                    }
                    2 if v[0] > 0 && v[1] > 0 && v[2] <= 10_000 && v[3] > v[0] && v[4] <= 2000 => {
                        batch.auction.push((self.records.len(), v));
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
                let role_invalid = match x.kind {
                    7 => d.to == [0; 20],
                    8 => d.caller == [0; 20] || d.to == [0; 20] || x.beneficiary.0.0 == [0; 20],
                    _ => !owner || m.as_deref().is_none_or(|member| member.exiting),
                };
                let rejection = if role_invalid {
                    7
                } else if x.kind == 8 && full {
                    2
                } else if x.kind == 8 && next_index.is_none() {
                    6
                } else if key_occupied {
                    3
                } else if x.kind == 8 && x.amount < min {
                    4
                } else {
                    7
                };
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
                        } else {
                            d.reason = if !valid_role || key_occupied {
                                rejection
                            } else if busy {
                                5
                            } else if self.pending.len() == MAX_PENDING_KEY_REQUESTS {
                                1
                            } else {
                                7
                            };
                        }
                    }
                    if d.status == 1 && d.reason == 0 {
                        d.reason = 7;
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
                if key_occupied || role_invalid || (x.kind == 8 && !can_create) {
                    d.reason = rejection;
                }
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
                            created: r.body.context.height,
                            active: x.amount,
                            permitted: true,
                            ..Default::default()
                        });
                        d.entity = next_index.expect("creation requires an available index");
                        self.last_index = Some(d.entity);
                        d.status = 2
                    }
                }
            }
            9 | 10 => {
                if let Some(m) = m
                    && !m.exiting
                    && (x.kind != 10 || !m.recoverable(min) || recoverable > 1)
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
            && matches!(x.kind, 5 | 14 | 18)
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
            d.accepted_time = r.body.context.execution_time;
        }
        if enqueue {
            d.position = self.tail;
            self.queue.push_back(x.sequence);
            self.tail += 1;
            d.enqueue = r.body.context.parent.e + 1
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

// The STF separately reconstructs and authenticates this BAL with evm2. Fold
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

// One member request can occupy the slot. The second deposit and retired
// kinds fail before they can allocate a sequence or lock any funds.
fn verify_topups(data: &Value, header: &[&[u8]], record: &ReplayRecord, escrow: &[u8]) {
    let height = record.header.height;
    let bal = verified_access_list(data, header);
    let (writes, statuses): (&[_], &[_]) = match height {
        1 => (&[(1, 100), (5, 0)], &[1, 0, 0, 0]),
        2 => (&[(1, 30), (5, 51), (6, 0)], &[1, 0, 1, 1, 1]),
        _ => unreachable!(),
    };
    assert_gwei_writes(&bal, escrow, writes, height);
    verify_receipts(data, header, record, statuses);
}

fn verify_receipts(data: &Value, header: &[&[u8]], record: &ReplayRecord, statuses: &[u8]) {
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
                .map(|item| decode_hub_item(item))
                .collect::<Result<Vec<_>, _>>()
        });
        let expected = row["error"].as_str().unwrap();
        if expected.is_empty() {
            let list = actual.unwrap();
            assert_eq!(list.len(), 1);
            let production = metis_protocol::hub::decode_prefix(&raw).unwrap();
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
                metis_protocol::hub::decode_prefix(&raw).is_err(),
                "{}",
                row["name"]
            );
        }
    }
}

fn decode_hub_item(raw: &[u8]) -> Result<HubItem, &'static str> {
    if raw.len() != 512 {
        return Err("invalid Hub item length");
    }
    if raw[..24] != [0; 24] || raw[24..32] == [0; 8] {
        return Err("unsupported or noncanonical Hub request");
    }
    let encoded = raw;
    let item =
        <HubItem as SolValue>::abi_decode_validate(encoded).map_err(|_| "invalid Hub ABI")?;
    let canonical_terms = if matches!(item.kind, 0..=2 | 5 | 16..=18) {
        !item.applicant.is_zero()
            && item.values == [0; 5]
            && item.beneficiary.is_zero()
            && item.keyId.is_zero()
            && match item.kind {
                0 | 16 => item.applicant == item.recipient && item.amount > 0,
                1 => {
                    item.applicant
                        == alloy_primitives::address!("4200000000000000000000000000000000001102")
                        && item.entity == 0
                        && item.amount > 0
                        && item.recipient.is_zero()
                }
                2 | 17 => !item.recipient.is_zero() && item.amount > 0,
                _ => item.recipient.is_zero() && item.amount == 0,
            }
    } else {
        (6..=15).contains(&item.kind)
    };
    if item.abi_encode() != encoded || !canonical_terms {
        return Err("unsupported or noncanonical Hub request");
    }
    Ok(item)
}

// The BAL contains the final value of each storage slot for each transaction index.
// Recover the outstanding Solidity mapping(uint64 => bytes) entry from H=1.
fn verify_hub_queue_writes(bal: &[u8], hub: &[u8], h: u64, time: u64, backlog: &mut Vec<u8>) {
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
    let spec: Value =
        serde_json::from_str(include_str!("../../../../spec/state/key-reveal.json")).unwrap();
    let storage = &spec["fee"]["storage"];
    let cursor_slot = U256::from(storage["hubCursors"].as_u64().unwrap());
    let queue_slot = storage["hubQueue"].as_u64().unwrap();
    // The cursor packs exported in the low word and allocated immediately above it.
    let cursor =
        |exported: u64, allocated: u64| (U256::from(allocated) << 64) | U256::from(exported);
    let entry = U256::from_be_bytes(keccak256(&(17_u64, queue_slot).abi_encode()).0);
    match h {
        1 => {
            assert_eq!(codes.len(), 0);
            assert_eq!(slots[&cursor_slot].last(), Some(&(20, cursor(16, 17))));
            let (index, length) = *slots[&entry].last().unwrap();
            assert_eq!(index, 19);
            let size = length.to::<usize>() / 2;
            assert!(size >= 32 && length == U256::from(size * 2 + 1));
            let base = U256::from_be_bytes(keccak256(&entry.to_be_bytes::<32>()).0);
            for offset in 0..size.div_ceil(32) {
                let value = slots
                    .get(&(base + U256::from(offset)))
                    .map_or(U256::ZERO, |writes| {
                        let &(index, value) = writes.last().unwrap();
                        assert_eq!(index, 19);
                        value
                    });
                backlog.extend(value.to_be_bytes::<32>());
            }
            backlog.truncate(size);
            let item = decode_hub_item(backlog).unwrap();
            assert_eq!(
                (item.sequence, item.enqueuedHeight, item.amount),
                (17, 1, 1)
            );
            assert_eq!(item.enqueuedExecutionTime, time);
        }
        4 => {
            assert!(codes.is_empty());
            assert_eq!(
                slots[&cursor_slot],
                [(3, cursor(16, 18)), (4, cursor(18, 18))]
            );
            assert_eq!(slots[&entry], [(4, U256::ZERO)]);
        }
        5 => {
            assert_eq!(codes.len(), 0);
            assert!(slots.is_empty());
        }
        _ => unreachable!(),
    }
}

#[test]
fn exhausted_sequencer_index() {
    use flate2::read::GzDecoder;
    use metis_protocol::{NetworkInstanceID, native::NativeParent};

    let raw =
        include_bytes!("../../../../spec/testvectors/origin-queue-minbond/index-exhausted.json.gz");
    let case: Value = serde_json::from_reader(GzDecoder::new(&raw[..])).unwrap();
    let step = &case["Step"];
    let record = ReplayRecord::decode_canonical(&bytes(&step["Record"])).unwrap();
    let prefix = bytes(&step["Requests"][0]);
    assert_eq!(prefix[0], metis_protocol::hub::REQUEST_TYPE);
    let hub = addresses::L2_REQUEST_HUB.into_array();

    // Apply the actual request against the authenticated synthetic parent.
    let network = NetworkInstanceID(Hash(record.body.context.network_instance_id));
    let parent = Hash(record.body.context.parent.consensus_root);
    let witness = bytes(&step["Witness"]);
    let state = NativeParent::open(network, parent, &witness).unwrap();
    let items = metis_protocol::hub::decode_prefix(&prefix[1..]).unwrap();
    let effects = state
        .apply(
            &record.replay_inputs(),
            Some(&record.key_reveal_witnesses),
            &items,
            hub,
            None,
            None,
        )
        .unwrap();
    assert_eq!(effects.root.0, record.header.consensus_root);
    assert_eq!(effects.deposit_outcomes.len(), 1);
    assert!(!effects.deposit_outcomes[0].1);
    assert!(effects.identities.is_empty());

    // Independently derive the disposition from the same empty roster and
    // a last index that cannot be represented by allocating historical rows.
    let cold = include_bytes!("../../../../spec/testvectors/production/cold.json.gz");
    let history: Value = serde_json::from_reader(GzDecoder::new(&cold[..])).unwrap();
    let mut model = Model::new(
        &history["Manifest"],
        ProtocolVersion::V1.rules().unwrap().execution_parameters,
    );
    assert!(model.entities.is_empty());
    model.last_index = Some(u64::MAX);
    let mut batch = RequestBatch {
        frozen: &[],
        min: model.min,
        delay: model.delay,
        timeout: model.timeout,
        handed_over: vec![],
        auction: vec![],
    };
    let raw = decode_hub_prefix(&prefix[1..]).unwrap();
    assert_eq!(raw.len(), 1);
    let item = decode_hub_item(&raw[0]).unwrap();
    assert_eq!(item.kind, 8);
    model
        .consume(&record, item, &hub, &mut batch, None)
        .unwrap();
    assert!(model.pending.is_empty() && model.entities.is_empty());
    assert_eq!(model.last_index, Some(u64::MAX));
    let result = &model.records[0];
    assert_eq!((result.status, result.reason), (1, 6));
    assert_eq!(result.ssz(), bytes(&case["Disposition"]));
}

#[test]
fn request_histories() {
    let manifest: Value =
        serde_json::from_str(include_str!("../../../../spec/genesis/manifest.json")).unwrap();
    let mut rows: Vec<Value> = serde_json::from_str(include_str!(
        "../../../../spec/testvectors/genesis_state.json"
    ))
    .unwrap();
    let rules = ProtocolVersion::V1.rules().unwrap();
    // Rebuild all key bindings from the working roles, including rotations.
    rows.retain(|r| r["Namespace"] != 31);
    let hub = addresses::L2_REQUEST_HUB.into_array();
    let escrow = addresses::L2_DEPOSIT_ESCROW.into_array();
    let genesis: Value =
        serde_json::from_str(include_str!("../../../../spec/genesis/commitments.json")).unwrap();
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors/requests");
    let mut files: Vec<_> = std::fs::read_dir(&dir)
        .unwrap()
        .map(|entry| entry.unwrap().path())
        .filter(|p| p.to_str().unwrap().ends_with(".json.gz"))
        .collect();
    files.extend(
        std::fs::read_dir(dir.with_file_name("production"))
            .unwrap()
            .map(|entry| entry.unwrap().path())
            .filter(|p| p.extension().is_some_and(|ext| ext == "gz")),
    );
    files.sort();
    const BACKLOG_HISTORY: &str = "TestHubBacklogAcrossConsensusOnlyResults.json.gz";
    const PRINCIPAL_ORDER: &str = "TestPrincipalRequestOrder.json.gz";
    let qualification_histories = [
        ("TestPermanentSequencers.json.gz", 1),
        ("TestPermanentSequencersNoReveal.json.gz", 2),
        ("TestPermanentSequencersInvalidPayload.json.gz", 3),
    ];
    let required_lengths = [
        ("cold.json.gz", 5),
        ("mixed.json.gz", 5),
        ("reentry.json.gz", 5),
        ("expiry-self.json.gz", 8),
        ("expiry-auction.json.gz", 8),
        ("withdrawals-expiry-self.json.gz", 10),
        ("withdrawals-expiry-auction.json.gz", 10),
        (BACKLOG_HISTORY, 5),
        (PRINCIPAL_ORDER, 6),
        ("TestOperatorRotation.json.gz", 4),
        ("TestConsecutiveKeyRotations.json.gz", 2),
        ("TestInvalidKeyReveal.json.gz", 5),
        ("TestRejectedKeyRevealReplay.json.gz", 3),
        ("TestKeyRevealAutomaticCancellation.json.gz", 6),
        ("TestKeyRevealPendingCapacity.json.gz", 6),
        ("TestKeyRevealExpiry.json.gz", 6),
        ("TestSeededKeyRevealDifferential.json.gz", 9),
        ("TestMaximumKeyRevealExpiryWork.json.gz", 4),
        ("TestKeyRevealFeeLifecycle.json.gz", 3),
        ("TestKeyRevealDAFeeBeforeAdmission.json.gz", 2),
        ("TestKeyRevealEscrowCoinbase.json.gz", 4),
        ("TestMaximumKeyRevealFeeWork.json.gz", 2),
        ("TestAllKeyRevealFeeRefunds.json.gz", 1),
        ("TestKeyRevealPricingAfterConsensusOnly.json.gz", 3),
        ("TestRequestAuthorityAndExit.json.gz", 6),
        ("TestEndBlockBeneficiaryChange.json.gz", 7),
        ("TestNativePayments.json.gz", 6),
        ("TestPrincipalWithdrawalIndices.json.gz", 6),
        ("TestEndBlockRaisedBid.json.gz", 2),
        ("TestRecommittedBeneficiary.json.gz", 2),
        ("TestFullPaymentPrefix.json.gz", 7),
        ("TestFullBlockSystemWork.json.gz", 7),
        ("TestMaximumEvidenceRecord.json.gz", 4),
        ("TestBatchedSequencerGrowth.json.gz", 13),
        ("TestWeightedWinnerGovernance.json.gz", 9),
        ("TestIdentityUpdateLimit.json.gz", 5),
        ("TestEmptyRegistration.json.gz", 3),
        ("TestJailExpiryOpen.json.gz", 5),
        ("TestCreationMinBond.json.gz", 3),
        ("TestMaximumRecoveryNormal.json.gz", 1),
        ("TestMaximumRecoveryNoReveal.json.gz", 1),
        ("TestMaximumRecoveryInvalidPayload.json.gz", 1),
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
    let protocol_version = rules.protocol_version.0;
    assert_eq!(manifest["ProtocolVersion"], protocol_version);
    let execution_config_root = rules.execution_config.root();
    for file in files {
        let mut seeded_slots = BTreeMap::new();
        let mut seeded_balances = BTreeMap::new();
        let name = file.file_name().unwrap().to_str().unwrap();
        let res = Command::new("gzip").arg("-dc").arg(&file).output().unwrap();
        assert!(res.status.success(), "{name}");
        let history: Value = serde_json::from_slice(&res.stdout).unwrap();
        let anchor = &history["Genesis"];
        let mut initial_records;
        let rows = if let Some(records) = history["Records"].as_array() {
            initial_records = records.clone();
            initial_records.retain(|r| r["Namespace"] != 31);
            &initial_records
        } else {
            &rows
        };
        let expiry = name == "TestKeyRevealExpiry.json.gz";
        let custom = history.get("Manifest");
        let manifest = custom.unwrap_or(&manifest);
        if name == "TestBlockEndWitness.json.gz" {
            // Only the execution Genesis height differs from the default network.
            assert_eq!(history["ExecutionGenesis"], 41);
            assert_eq!(anchor["ConsensusStateRoot"], genesis["ConsensusStateRoot"]);
            assert_eq!(anchor["ExecutionStateRoot"], genesis["ExecutionStateRoot"]);
        } else if !expiry && custom.is_none() {
            assert_eq!(anchor, &genesis);
        }
        let mut model = Model::new(manifest, rules.execution_parameters);
        for role in manifest["Sequencers"].as_array().unwrap() {
            let algorithm = u16::try_from(role["Algorithm"].as_u64().unwrap()).unwrap();
            let id = tagged(
                b"METIS_KEY_ID",
                &[
                    &bytes(&manifest["Instance"]),
                    &algorithm.to_le_bytes(),
                    &bytes(&role["Key"]),
                ],
            );
            model.activated.insert(id, algorithm);
        }
        if expiry {
            model.min = 100;
            model.slash = 1;
            model.timeout = 8;
            model.entities[0].active = 100;
            model.entities[1].active = 200;
        }
        let mut gas_limit = model.execution[0];
        let mut native_parent: Root = bytes(&anchor["ConsensusStateRoot"]).try_into().unwrap();
        let mut initial = NativeTree::new(bytes(&manifest["Instance"]), rows);
        model.sync(&mut initial);
        assert_eq!(initial.root(), native_parent, "{name} Genesis ledger");
        let mut e = history["ExecutionGenesis"].as_u64().unwrap_or(0);
        let mut el_hash: Root = bytes(&anchor["ExecutionBlockHash"]).try_into().unwrap();
        let mut el_root: Root = bytes(&anchor["ExecutionStateRoot"]).try_into().unwrap();
        let genesis_header = container(&[
            bytes(&manifest["Instance"]).try_into().unwrap(),
            protocol_version.tree_hash_root().0,
            [0; 32],
            e.tree_hash_root().0,
            manifest["ChainID"].as_u64().unwrap().tree_hash_root().0,
            native_parent,
            el_hash,
            execution_config_root,
        ]);
        let mut parent = derive_block_id(HeaderRoot(Hash(genesis_header))).0.0;
        assert_eq!(
            parent.as_slice(),
            bytes(&anchor["GenesisBlockID"]),
            "{name} Genesis BlockID"
        );
        let deferred = name == BACKLOG_HISTORY;
        let mut backlog = Vec::new();
        let mut exit_owner_balance = None;
        let steps = history["Steps"].as_array().unwrap();
        assert!(!steps.is_empty(), "{name}");
        let qualification_kind = qualification_histories
            .iter()
            .find(|(file, _)| *file == name)
            .map(|(_, kind)| *kind);
        if qualification_kind.is_some() {
            assert_eq!(steps.len(), 7);
        }
        if let Some((_, length)) = required_lengths.iter().find(|(file, _)| *file == name) {
            assert_eq!(steps.len(), *length, "{name}");
        }
        for (i, data) in steps.iter().enumerate() {
            let mut r = ReplayRecord::from_ssz_bytes(&bytes(&data["Record"])).unwrap();
            let h = i as u64 + 1;
            assert_eq!(
                (
                    r.body.context.height,
                    r.header.height,
                    r.body.context.parent.h
                ),
                (h, h, h - 1)
            );
            assert_eq!(r.body.context.protocol_version.0, protocol_version);
            assert_eq!(r.header.execution_time, r.body.context.execution_time);
            assert!(r.header.time >= r.header.execution_time);
            assert_eq!(r.body.context.parent.consensus_root, native_parent);
            assert_eq!(r.body.tree_hash_root().0, r.header.body_root);
            native_parent = r.header.consensus_root;
            assert_eq!(r.body.context.parent.block_id, parent);
            assert_eq!(r.header.parent_id, parent);
            assert_eq!(r.body.context.parent.execution_hash, el_hash);
            assert_eq!(r.body.context.parent.execution_root, el_root);
            assert_eq!(
                r.body.context.network_instance_id.as_slice(),
                bytes(&manifest["Instance"])
            );
            assert_eq!(
                r.header.network_instance_id,
                r.body.context.network_instance_id
            );
            let hdr = bytes(&data["Header"]);
            let header = rlp_list(&hdr);
            assert_eq!(r.body.context.parent.e, e);
            assert_eq!(r.body.context.max_candidate_bytes, model.execution[2]);
            if r.header.kind == 1 {
                gas_limit = model.execution[0].min(gas_limit + gas_limit / 1024 - 1)
            }
            assert_eq!(decode_exact::<u64>(header[9]).unwrap(), gas_limit);
            if r.header.kind == 1 {
                assert_eq!(decode_exact::<u64>(header[22]).unwrap(), h);
                e += 1;
                assert_eq!(rlp_bytes(header[0]), el_hash);
                assert_eq!(rlp_bytes(header[19]), parent);
                el_hash = keccak256(&hdr).0;
                if let Some(a) = r.body.auction() {
                    assert_eq!(el_hash, a.bid.execution_hash);
                }
                el_root = rlp_bytes(header[3]).try_into().unwrap();
            } else if i > 0 {
                assert_eq!(data["Withdrawals"], steps[i - 1]["Withdrawals"]);
            } else {
                assert!(data["Withdrawals"].as_array().unwrap().is_empty());
            }
            assert_eq!(decode_exact::<u64>(header[8]).unwrap(), e);
            assert_eq!(r.header.execution_hash, el_hash);
            let open_time = r.body.context.open_time;
            if let metis_protocol::normal::Production::Validator(v) = &r.body.production {
                assert!(
                    model
                        .entities
                        .iter()
                        .all(|m| !m.recoverable(model.min) || m.jail > open_time)
                );
                assert_eq!(r.header.kind, 1);
                let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                match (name, h) {
                    ("cold.json.gz" | "reentry.json.gz", 2) => {
                        assert_eq!(input.transactions.len(), 3)
                    }
                    ("cold.json.gz" | "reentry.json.gz", 3) => {
                        assert_eq!(input.transactions.len(), 1)
                    }
                    ("cold.json.gz" | "reentry.json.gz", 4) => {
                        assert_eq!(input.key_reveals.len(), 1)
                    }
                    ("expiry-self.json.gz", 8) | ("withdrawals-expiry-self.json.gz", 10) => {
                        assert_eq!(input.transactions.len(), 48)
                    }
                    _ => assert_eq!(&r.original_input[..], &[8, 0, 0, 0, 8, 0, 0, 0]),
                }
                assert_eq!(
                    v.payload,
                    payload_commitment(
                        Hash(r.body.context.tree_hash_root().0),
                        ObjectDescriptor::new(1, 1, &r.original_input),
                        &[]
                    )
                    .0
                );
                assert_eq!(r.signer_keys.len(), 1);
                assert_eq!(r.signatures.len(), 1);
                signature(
                    b"METIS_BLOCK_SIGN",
                    r.header.tree_hash_root().0,
                    &r.signatures[0],
                    &model.validator,
                );
            } else {
                assert_eq!(
                    r.body.auction().unwrap().bid.payload,
                    payload_commitment(
                        Hash(r.body.auction().unwrap().bid.auction_id),
                        r.body.auction().unwrap().descriptor,
                        &[]
                    )
                    .0
                );

                let bidder_key = |bid: &Bid| -> Result<&[u8], &'static str> {
                    let m = &model.entities[usize::try_from(bid.sequencer_index).unwrap()];
                    assert!(
                        m.permitted
                            && !m.exiting
                            && !m.restricted
                            && bid.amount <= model.max
                            && m.active >= model.min
                            && bid.amount <= m.bid_balance
                    );
                    check_jail(open_time, m.jail)?;
                    Ok(&m.key)
                };
                if name == "TestOperatorRotation.json.gz" && h == 3 {
                    let retired =
                        metis_protocol::normal::Signature::new(bytes(&data["RetiredBidSignature"]))
                            .unwrap();
                    let (bid, sig) = (&r.replay.body.auction().unwrap().bid, &mut r.signatures[0]);
                    assert_eq!(bid.sequencer_index, 0);
                    signature(
                        b"METIS_BID_SIGN",
                        bid.tree_hash_root().0,
                        &retired,
                        &bytes(&manifest["Sequencers"][0]["Key"]),
                    );
                    let original = std::mem::replace(sig, retired);
                    assert_eq!(verify_winner(&r, bidder_key), Err("wrong Bid signer"));
                    r.signatures[0] = original;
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
                    r.body.auction_mut().unwrap().descriptor.original_length += 1;
                    assert_eq!(
                        verify_winner(&r, bidder_key),
                        Err("invalid candidate descriptor length")
                    );
                    r.body.auction_mut().unwrap().descriptor.original_length -= 1;
                }
                verify_winner(&r, bidder_key).unwrap();
                signature(
                    b"METIS_BLOCK_SIGN",
                    r.header.tree_hash_root().0,
                    &r.signatures[1],
                    &model.validator,
                );
            }
            if name == "TestNativePayments.json.gz" && h <= 2 {
                verify_topups(data, &header, &r, &escrow);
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
            match r.header.kind {
                1 => {
                    assert_eq!(
                        Input::from_ssz_bytes(&r.original_input)
                            .unwrap()
                            .as_ssz_bytes()
                            .as_slice(),
                        &r.original_input[..]
                    );
                    if let Some(a) = r.body.auction() {
                        assert_eq!(a.descriptor, ObjectDescriptor::new(1, 1, &r.original_input));
                        let m = &mut model.entities[a.bid.sequencer_index as usize];
                        m.bid_balance -= a.bid.amount;
                        assert_eq!(rlp_bytes(header[2]), m.beneficiary);
                        if model.pool >= model.reward {
                            model.pool -= model.reward;
                        }
                    } else {
                        assert_eq!(rlp_bytes(header[2]), model.beneficiary);
                    }
                    model.penalty = 0;
                    model.withdraw(&r, &data["Withdrawals"], &header);
                    let mut batch = RequestBatch {
                        frozen: &frozen,
                        min,
                        delay,
                        timeout: model.timeout,
                        handed_over: vec![false; frozen.len()],
                        auction: Vec::new(),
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
                            let x = decode_hub_item(&raw).unwrap();
                            if qualification_kind.is_some() && (15..=21).contains(&x.sequence) {
                                let (family, values) = [
                                    (2, [1000, 200, 1, 30000, 2000]),
                                    (2, [1001, 200, 1, 30000, 2000]),
                                    (2, [1001, 200, 10001, 30000, 2000]),
                                    (2, [25000, 200, 1, 30000, 2000]),
                                    (2, [1000, 200, 1, 30000, 2000]),
                                    (2, [1000, 200, 10001, 30000, 2000]),
                                    (3, [0, i64::MAX as u64 + 1, 0, 0, 0]),
                                ][x.sequence as usize - 15];
                                assert_eq!((x.kind, x.entity, x.values), (6, family, values));
                            }
                            if deferred && h == 4 {
                                match x.sequence {
                                    17 => {
                                        assert_eq!(raw.as_ref(), backlog.as_slice());
                                        assert_eq!((x.enqueuedHeight, x.amount), (1, 1));
                                    }
                                    18 => assert_eq!((x.enqueuedHeight, x.amount), (4, 2)),
                                    _ => panic!("unexpected request after CL-only results"),
                                }
                            }
                            model.consume(&r, x, &hub, &mut batch, None).unwrap();
                            if deferred && h == 4 && model.records.len() == 18 {
                                let duplicate = decode_hub_item(&backlog).unwrap();
                                assert_eq!(
                                    model.consume(&r, duplicate, &hub, &mut batch, None),
                                    Err("hub request sequence mismatch")
                                );
                            }
                        }
                    }
                    for (i, v) in batch.auction {
                        if v[0] <= min
                            || model.entities.iter().all(|m| m.exiting)
                            || model.entities.iter().any(|m| m.recoverable(v[0]))
                        {
                            [
                                model.min,
                                model.max,
                                model.slash,
                                model.max_bond,
                                model.boost_bps,
                            ] = v;
                            model.records[i].status = 2;
                        }
                    }
                }
                2 => {
                    let m =
                        &mut model.entities[r.body.auction().unwrap().bid.sequencer_index as usize];
                    m.bid_balance -= r.body.auction().unwrap().bid.amount;
                    model.penalty += r.body.auction().unwrap().bid.amount;
                    if model.jail > 0 {
                        m.jail = r.header.time + model.jail
                    }
                }
                3 => {
                    let m =
                        &mut model.entities[r.body.auction().unwrap().bid.sequencer_index as usize];
                    let slash = (m.active * model.slash).div_ceil(10_000);
                    m.active -= slash;
                    m.bid_balance -= r.body.auction().unwrap().bid.amount;
                    model.penalty += slash + r.body.auction().unwrap().bid.amount;
                    m.restricted = true;
                }
                _ => panic!("unknown result"),
            }
            if name == "TestSeededKeyRevealDifferential.json.gz" && r.header.kind == 1 {
                compare_seeded_fields(
                    &model,
                    data,
                    &header,
                    &escrow,
                    &r.body.context.network_instance_id,
                    &mut seeded_slots,
                    &mut seeded_balances,
                );
            }
            if name == "TestInvalidKeyReveal.json.gz" && h == 2 {
                assert_eq!((r.header.kind, r.body.predicate()), (1, 0));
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
                        r.body.predicate(),
                        r.body.auction().unwrap().bid.sequencer_index
                    ),
                    (3, 3, 1)
                );
                assert_eq!(r.original_input.len(), 1 << 20);
                assert_eq!(
                    r.body.auction().unwrap().descriptor,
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
                            &r.header.network_instance_id,
                            &1u16.to_le_bytes(),
                            &reveal.public_key,
                        ],
                    );
                    assert_eq!(id, request.keyId.0);
                    let digest = tagged(
                        b"METIS_OPERATOR_POP",
                        &[
                            &r.header.network_instance_id,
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
                assert_eq!((r.header.kind, r.body.predicate()), (1, 0));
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
                        r.body.predicate(),
                        r.body.auction().unwrap().bid.sequencer_index
                    ),
                    (3, 3, 0)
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
                assert_eq!(model.penalty, 106);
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
                                r.body.predicate(),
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
                                r.body.predicate(),
                                r.body.auction().unwrap().bid.sequencer_index
                            ),
                            (3, 3, 1)
                        );
                        assert_eq!(model.records[1].status, 1);
                        assert!(model.pending.is_empty());
                        assert_eq!(model.penalty, 106);
                    }
                    _ => unreachable!(),
                }
            }
            if r.header.kind == 3
                && (qualification_kind == Some(3) || name == "TestSlashAndRestore.json.gz")
            {
                assert_eq!(r.body.predicate(), 1);
                assert_eq!(&r.original_input[..], &[0xff]);
                assert_eq!(
                    r.body.auction().unwrap().descriptor,
                    ObjectDescriptor::new(1, 1, &r.original_input)
                );
                assert_eq!(
                    Input::from_ssz_bytes(&r.original_input).unwrap_err(),
                    ssz::DecodeError::InvalidLengthPrefix {
                        len: 1,
                        expected: 4
                    }
                );
            }
            if name.starts_with("TestMaximumRecovery") {
                let expected: Vec<Root> = data["AuthStatementRoots"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|root| bytes(root).try_into().unwrap())
                    .collect();
                assert_eq!(r.replay_inputs().auth_roots().unwrap(), expected);
            }
            let recovery_case = match name {
                "TestMaximumRecoveryNormal.json.gz" => 3,
                "TestMaximumRecoveryNoReveal.json.gz" => 4,
                "TestMaximumRecoveryInvalidPayload.json.gz" => 6,
                "TestMaximumRecoveryRecords.json.gz" => h,
                _ => 0,
            };
            if matches!(recovery_case, 3 | 4 | 6) {
                assert_eq!(model.entities.len(), 64);
                assert_eq!(
                    (
                        r.body.auction().unwrap().bid.sequencer_index,
                        r.body.auction().unwrap().bid.amount
                    ),
                    (u64::from(recovery_case == 4), 2)
                );
                let (kind, size, payload) = match recovery_case {
                    3 => (1, 947946, 936576),
                    4 => (2, 11370, 0),
                    _ => (3, 1059946, 1048576),
                };
                assert_eq!(
                    (
                        r.header.kind,
                        r.as_ssz_bytes().len(),
                        r.original_input.len()
                    ),
                    (kind, size, payload)
                );
                assert!(
                    r.body.auction().unwrap().decision_window_start
                        > r.body.auction().unwrap().selection.reveal_deadline + 1
                );
                let deadline = verify_decision_window(&r).unwrap();
                if kind == 2 {
                    assert!(r.header.time >= deadline);
                }
            }
            if (name == "TestMaximumEvidenceRecord.json.gz" && h == 4) || recovery_case == 6 {
                assert_eq!(r.header.kind, 3);
                assert_eq!(r.body.predicate(), 1);
                assert_eq!(r.original_input.len(), 1 << 20);
                assert_eq!(
                    r.body.auction().unwrap().descriptor,
                    ObjectDescriptor::new(1, 1, &r.original_input)
                );
                assert_eq!(
                    Input::from_ssz_bytes(&r.original_input).unwrap_err(),
                    ssz::DecodeError::OffsetOutOfBounds(u32::MAX as usize)
                );
            }
            if name == "TestSlashAndRestore.json.gz" {
                let (kind, index, bond, minimum, restricted, exiting, penalty) = [
                    (1, 0, 21000, 18900, false, false, 0),
                    (3, 1, 18900, 18900, true, false, 2101),
                    (1, 1, 18901, 18901, false, false, 0),
                    (3, 0, 18900, 18901, true, false, 2101),
                    (1, 0, 18900, 18901, false, false, 0),
                    (1, 0, 18900, 18900, false, false, 0),
                ][i];
                let member = &model.entities[index];
                assert!(member.permitted && !member.exited);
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
                        (
                            r.body.auction().unwrap().bid.sequencer_index,
                            model.records[5].status
                        ),
                        (1, 2)
                    );
                }
                if h == 6 {
                    assert_eq!(model.records[6].status, 2);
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
                    assert_eq!(r.body.context.execution_time, early);
                }
                if h == 5 {
                    assert_eq!(r.body.context.execution_time, late - 1);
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
                    verify_hub_queue_writes(
                        &verified_access_list(data, &header),
                        &hub,
                        h,
                        r.body.context.execution_time,
                        &mut backlog,
                    );
                } else {
                    assert_eq!(data["Header"], steps[0]["Header"]);
                    assert_eq!(data["Requests"], steps[0]["Requests"]);
                }
            }
            if let Some(kind) = qualification_kind {
                // Governance takes effect at the next Open, without mutating
                // the bonds or removing newly ineligible members from Reg.
                let (expected_kind, expected_min, end) = [
                    (1, 1000, 0),
                    (1, 1000, 0),
                    (1, 1001, 3),
                    (1, 1000, 7),
                    (kind, 1000, 7),
                    (1, 1001, 8),
                    if kind == 1 {
                        (1, 1000, 9)
                    } else {
                        (kind, 1001, 8)
                    },
                ][i];
                assert_eq!(r.header.kind, expected_kind);
                match expected_kind {
                    2 => {
                        assert!(r.original_input.is_empty());
                        assert!(
                            r.header.time >= r.body.auction().unwrap().selection.reveal_deadline
                        );
                        assert_eq!(r.body.predicate(), 0);
                    }
                    3 => {}
                    _ => assert_eq!(r.body.predicate(), 0),
                }
                assert_eq!(model.min, expected_min);
                if h >= 3 {
                    assert_eq!((model.max, model.slash), (200, 1));
                }
                assert_eq!(model.entities.len(), if h == 1 { 2 } else { 16 });
                assert!(model.entities[..2].iter().all(|m| !m.exiting));
                for m in &model.entities[2..] {
                    assert_eq!((m.created, m.active, m.permitted), (2, 1000, true));
                    assert!(!m.exiting && !m.exited);
                }
                let statuses: Vec<_> = model.records[14..].iter().map(|r| r.status).collect();
                let expected = [2, 2, 1, 1, 2, 1, 1, 2, 2];
                assert_eq!(statuses, expected[..end]);
            }
            match (name, h) {
                ("TestCreationMinBond.json.gz", _) => {
                    let statuses: &[u8] = match h {
                        1 => &[1, 5, 5, 5],
                        2 => &[1, 2, 2, 5, 2],
                        3 => &[1, 2, 2, 1, 2],
                        _ => unreachable!(),
                    };
                    assert_eq!(
                        model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                        statuses
                    );
                    assert_eq!(
                        model.records[..4]
                            .iter()
                            .map(|r| r.amount)
                            .collect::<Vec<_>>(),
                        [99, 100, 101, 101]
                    );
                    assert_eq!(model.min, if h == 1 { 100 } else { 102 });
                    assert_eq!(model.entities.len(), if h == 1 { 2 } else { 4 });
                    if h >= 2 {
                        for (member, principal) in model.entities[2..].iter().zip([100, 101]) {
                            assert_eq!(
                                (member.active, member.created, member.bid_balance),
                                (principal, 2, 0)
                            );
                            assert!(!member.recoverable(model.min));
                        }
                    }
                }
                ("TestEmptyRegistration.json.gz", 1) => {
                    assert_eq!(model.entities.len(), 2);
                    assert!(model.entities.iter().all(|m| m.exiting && !m.exited));
                    let sample: metis_native_state::qualification::Interval = serde_json::from_str(
                        include_str!("../../../../spec/testvectors/origin-queue-minbond/empty.qualification.json")
                    ).unwrap();
                    assert_eq!(sample.public.pre_root.0.0, r.header.consensus_root);
                    assert!(sample.public.active.is_empty());
                }
                ("TestJailExpiryOpen.json.gz", 3..=5) => {
                    let m = &model.entities[1];
                    assert!(model.entities[0].exiting);
                    assert_eq!(model.records[2].status, 1);
                    assert!(m.recoverable(model.min));
                    assert_eq!(model.jail, 1);
                    if h == 3 {
                        assert!(m.jail > r.header.time);
                    } else if h == 4 {
                        assert_eq!(r.body.context.open_time + 1, m.jail);
                        assert!(r.body.auction().is_none());
                    } else {
                        assert_eq!(
                            (r.body.context.open_time, r.body.auction().unwrap().attempt),
                            (m.jail, 1)
                        );
                        assert_eq!(r.body.auction().unwrap().bid.sequencer_index, 1);
                    }
                }
                ("TestIdentityUpdateLimit.json.gz", _) => {
                    assert_eq!(
                        (
                            r.body.auction().unwrap().bid.sequencer_index,
                            r.body.auction().unwrap().bid.amount
                        ),
                        (0, 1)
                    );
                    assert_eq!(model.entities.len(), if h == 5 { 80 } else { 64 });
                    for m in &model.entities[2..18] {
                        assert!(m.exiting);
                        assert_eq!(m.exited, h == 5);
                        assert_eq!(m.active, if h == 1 { 200 } else { 0 });
                        assert_eq!(m.bid_balance, if h <= 2 { 200 } else { 0 });
                        assert_eq!(m.pending, [0, 200, 400, 200, 0][i]);
                    }
                    if h == 5 {
                        for (pos, m) in model.entities[18..34].iter().enumerate() {
                            assert_eq!(m.nomination, 65 + pos as u64);
                        }
                        for m in &model.entities[64..] {
                            assert_eq!((m.active, m.bid_balance, m.created), (200, 0, 5));
                            assert!(m.recoverable(model.min));
                        }
                    }
                }
                ("TestWeightedWinnerGovernance.json.gz", _) => {
                    let registered: Vec<_> = model
                        .entities
                        .iter()
                        .enumerate()
                        .filter(|(_, m)| !m.exiting)
                        .map(|(i, _)| i)
                        .collect();
                    assert_eq!(
                        registered.len(),
                        match h {
                            1 => 50,
                            4 => 62,
                            _ => 64,
                        }
                    );
                    if h == 2 {
                        assert!(model.records[..14].iter().all(|r| r.status == 2));
                        assert!(model.records[14..].iter().all(|r| r.status == 1));
                        assert!(model.entities[50..].iter().all(|m| m.bid_balance == 0));
                    }
                    if h == 4 {
                        assert_eq!(
                            model.records[18..24]
                                .iter()
                                .map(|r| r.status)
                                .collect::<Vec<_>>(),
                            [2, 1, 2, 1, 5, 5]
                        );
                        let bal = verified_access_list(data, &header);
                        let tx_count = Input::from_ssz_bytes(&r.original_input)
                            .unwrap()
                            .transactions
                            .len() as u64;
                        for (n, amount) in [(50, 11u64), (51, 12)] {
                            let writes = balance_changes(&bal, &model.entities[n].owner);
                            let (last, prior) = writes.split_last().unwrap();
                            assert_eq!(last.0, tx_count + 1);
                            assert_eq!(
                                last.1 - prior.last().unwrap().1,
                                U256::from(amount * 1_000_000_000)
                            );
                        }
                    }
                    if h == 5 {
                        verify_receipts(data, &header, &r, &[0, 0, 1, 1, 1, 1]);
                        assert_eq!(model.entities[64].bid_balance, 0);
                    }
                    if h >= 5 {
                        assert_eq!(
                            registered,
                            (0..66)
                                .filter(|i| !matches!(i, 50 | 51))
                                .collect::<Vec<_>>()
                        );
                    }
                    if h >= 7 {
                        let (winner, paid, cap, boost) = [
                            (64, 90, 10_000, 2000),
                            (2, 98, 20_000, 2000),
                            (0, 100, 10_000, 0),
                        ][i - 6];
                        assert_eq!(
                            (
                                r.body.auction().unwrap().bid.sequencer_index,
                                r.body.auction().unwrap().bid.amount
                            ),
                            (winner, paid)
                        );
                        let before = &frozen[winner as usize];
                        let after = &model.entities[winner as usize];
                        assert_eq!(
                            (after.active, after.bid_balance + paid),
                            (before.active, before.bid_balance)
                        );
                        let candidates = [(0, 100), (2, 98), (17, 95), (64, 90)];
                        let highest = candidates
                            .into_iter()
                            .max_by_key(|&(idx, bid)| {
                                metis_protocol::native::weighted_score(
                                    bid,
                                    frozen[idx].active,
                                    1000,
                                    cap,
                                    boost,
                                )
                                .unwrap()
                            })
                            .unwrap();
                        assert_eq!(highest, (winner as usize, paid));
                    }
                }
                ("TestBatchedSequencerGrowth.json.gz", _) => {
                    assert_eq!(
                        (
                            r.body.auction().unwrap().bid.sequencer_index,
                            r.body.auction().unwrap().bid.amount
                        ),
                        (0, if h == 13 { 2 } else { 1 })
                    );
                    let members = (2 + 16 * (h / 2)).min(64);
                    let funded = (16 * h.saturating_sub(8)).min(62);
                    assert_eq!(model.entities.len() as u64, members);
                    for (i, member) in model.entities[2..].iter().enumerate() {
                        assert!(member.recoverable(100));
                        assert_eq!(member.active, 200);
                        assert_eq!(member.bid_balance, if i < funded as usize { 2 } else { 0 });
                    }
                    if h == 13 {
                        assert_eq!(model.entities[0].bid_balance, 186);
                        assert_eq!(model.records.len(), 124);
                        assert!(model.records.iter().all(|r| r.status == 2));
                    }
                }
                ("TestPrincipalWithdrawalIndices.json.gz", _) => {
                    assert_eq!(model.paid, h.saturating_sub(3));
                    if h >= 4 {
                        let withdrawal = &data["Withdrawals"][0];
                        let (index, entity) =
                            [("0x0", "0x1"), ("0x1", "0x0"), ("0x2", "0x0")][i - 3];
                        assert_eq!(withdrawal["index"], index);
                        assert_eq!(withdrawal["validatorIndex"], entity);
                    }
                }
                (PRINCIPAL_ORDER, _) => {
                    assert_eq!((r.header.kind, e), (1, h));
                    let statuses: &[u8] = match h {
                        1 => &[5, 5],
                        2 => &[2, 2],
                        3 => &[2, 2, 3, 2],
                        4 => &[2, 2, 3, 2, 2, 3, 2],
                        5 => &[2, 2, 4, 2, 2, 3, 2],
                        6 => &[2, 2, 4, 2, 2, 4, 2],
                        _ => unreachable!(),
                    };
                    assert_eq!(
                        model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                        statuses
                    );
                    assert_eq!(model.min, if h < 4 { 1000 } else { 900 });
                    assert_eq!(model.entities.len(), if h == 1 { 2 } else { 4 });
                    for (offset, member) in model.entities[2..].iter().enumerate() {
                        assert!(member.permitted && !member.exited && !member.exiting);
                        let active = match h {
                            2 => 1000,
                            3 => [850, 1100][offset],
                            _ => 950,
                        };
                        let pending = if (3..=4).contains(&(h - offset as u64)) {
                            150
                        } else {
                            0
                        };
                        assert_eq!(
                            (member.created, member.active, member.pending),
                            (2, active, pending)
                        );
                    }
                    if h == 3 || h == 4 {
                        let bal = verified_access_list(data, &header);
                        let writes: &[_] = if h == 3 {
                            &[(3, 100), (5, 0)]
                        } else {
                            &[(1, 100), (4, 0)]
                        };
                        assert_gwei_writes(&bal, &escrow, writes, h);
                        assert_gwei_writes(&bal, &model.records[2].to, &[], h);
                        if h == 3 {
                            verify_receipts(data, &header, &r, &[1, 0, 1, 0]);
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
                    assert_eq!((model.records[4].entity, model.records[5].entity), (2, 0));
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
                    assert_eq!(
                        created.beneficiary,
                        if h == 3 {
                            created.owner
                        } else {
                            model.records[10].to
                        }
                    );
                    assert_eq!(
                        (
                            r.body.auction().unwrap().bid.sequencer_index,
                            created.active,
                            created.bid_balance
                        ),
                        if h == 3 { (0, 2000, 2) } else { (2, 2000, 0) }
                    );
                }
                ("TestConsecutiveKeyRotations.json.gz", 1) => {
                    assert_eq!(
                        model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                        [5, 1, 5]
                    );
                    assert_eq!(model.pending.keys().copied().collect::<Vec<_>>(), [1, 3]);
                }
                ("TestConsecutiveKeyRotations.json.gz", 2) => {
                    assert_eq!(
                        model.records.iter().map(|r| r.status).collect::<Vec<_>>(),
                        [2, 1, 2, 5, 2]
                    );
                    assert_eq!(model.pending.keys().copied().collect::<Vec<_>>(), [4]);
                    assert_eq!(model.beneficiary, model.records[4].to);
                    assert_eq!(&model.validator, &r.key_reveal_witnesses[0].public_key[..]);
                    assert_eq!(
                        &model.entities[0].key,
                        &r.key_reveal_witnesses[1].public_key[..]
                    );
                }
                (_, 2) if qualification_kind.is_some() => {
                    assert_eq!(model.entities.len(), 16);
                    assert_eq!(model.records.len(), 14);
                    for r in &model.records {
                        assert_eq!((r.status, r.entity), (2, r.seq + 1));
                        assert_eq!(model.entities[r.entity as usize].bid_balance, 0);
                    }
                }
                ("TestEndBlockBeneficiaryChange.json.gz", _) => {
                    let m = &model.entities[0];
                    let old = &manifest["Sequencers"][0];
                    let new_beneficiary = model.records[0].to;
                    let count = [1, 1, 2, 3, 4, 5, 6][i];
                    assert_eq!(model.records.len(), count);
                    assert!(model.records.iter().take(5).all(|r| r.status == 2));
                    if h == 7 {
                        assert_eq!((m.pending, model.records[5].status), (1000, 3));
                    }
                    assert_eq!(m.nomination, [0, 0, 2, 3, 0, 0, 0][i]);
                    assert_eq!(
                        m.owner.as_slice(),
                        bytes(&old[if h < 5 { "Owner" } else { "Beneficiary" }])
                    );
                    assert_eq!(
                        m.beneficiary.as_slice(),
                        if h < 6 {
                            new_beneficiary.to_vec()
                        } else {
                            bytes(&old["Beneficiary"])
                        }
                    );
                    assert_eq!(
                        rlp_bytes(header[2]),
                        if h == 1 || h == 7 {
                            bytes(&old["Beneficiary"])
                        } else {
                            new_beneficiary.to_vec()
                        }
                    );
                    assert!(data["Withdrawals"].as_array().unwrap().is_empty());
                }
                ("TestRequestAuthorityAndExit.json.gz", 2..=6) => {
                    let m = &model.entities[0];
                    assert!(m.exiting && m.permitted);
                    assert_eq!(model.records[0].status, 6);
                    assert_eq!(
                        (m.active, m.pending, m.bid_balance, m.exited),
                        [
                            (21000, 0, 19999, false),
                            (0, 21000, 19999, false),
                            (0, 40999, 0, false),
                            (0, 19999, 0, false),
                            (0, 0, 0, true)
                        ][i - 1]
                    );
                    if h >= 3 {
                        assert_eq!(model.records[4].status, 1);
                    }
                    if h >= 4 {
                        for (j, request) in model.records[5..7].iter().enumerate() {
                            assert_eq!(
                                (request.entity, request.to, request.amount, request.status),
                                (
                                    0,
                                    m.owner,
                                    [21000, 19999][j],
                                    if h >= 5 + j as u64 { 4 } else { 3 }
                                )
                            );
                        }
                    }
                    let writes = balance_changes(&verified_access_list(data, &header), &m.owner);
                    if h == 4 {
                        exit_owner_balance = Some(writes.last().unwrap().1);
                    }
                    if h >= 5 {
                        let amount = if h == 5 { 21000 } else { 40999 };
                        assert_eq!(
                            writes,
                            [(
                                1,
                                exit_owner_balance.unwrap() + U256::from(amount * 1_000_000_000u64)
                            )]
                        );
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
                        1 => &[5],
                        2 => &[5, 2],
                        3 => &[6, 2, 2],
                        4 => &[6, 2, 2, 5],
                        5 | 6 => &[6, 2, 2, 6, 2],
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
                    assert_eq!(model.pending.len(), usize::from(matches!(h, 1 | 2 | 4)));
                }
                ("TestAllKeyRevealFeeRefunds.json.gz", _) => {
                    assert_eq!(model.records.len(), 16);
                    assert!(model.records.iter().all(|record| record.status == 2));
                    assert!(model.pending.is_empty());
                }
                ("TestKeyRevealExpiry.json.gz", 2..=6) => {
                    let rotation = &model.records[1];
                    assert_eq!((rotation.pending_since_h, rotation.expires_at_h), (1, 9));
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
                    assert_eq!(model.pending.len(), 16);
                }
                ("TestKeyRevealPendingCapacity.json.gz", _) => {
                    let expected = match h {
                        1..=4 => vec![5; h as usize * 16],
                        5 => [vec![5; 64], vec![1]].concat(),
                        6 => [vec![2], vec![5; 63], vec![1, 5]].concat(),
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
                    assert_eq!(model.pending.len(), 16 * h.min(4) as usize);
                }
                ("TestNativePayments.json.gz", _) => {
                    let m = &model.entities[0];
                    let (active, pending, bid, paid) = [
                        (21100, 0, 19999, 0),
                        (21100, 0, 20028, 0),
                        (20100, 1000, 20027, 0),
                        (20100, 1010, 20016, 0),
                        (20100, 10, 20015, 1),
                        (20100, 0, 20014, 2),
                    ][i];
                    assert_eq!(
                        (m.active, m.pending, m.bid_balance, model.paid),
                        (active, pending, bid, paid)
                    );
                    if h == 2 {
                        assert_eq!(model.pool, 51);
                    }
                    if h >= 5 {
                        assert_eq!(model.records[5].status, 1);
                    }
                    if h >= 4 {
                        assert_eq!((model.records[3].kind, model.records[4].kind), (2, 17));
                        assert_eq!((model.records[3].entity, model.records[4].entity), (0, 0));
                    }
                }
                ("TestEndBlockRaisedBid.json.gz", 1 | 2) => {
                    let bidder =
                        &model.entities[r.body.auction().unwrap().bid.sequencer_index as usize];
                    assert_eq!(
                        r.body.auction().unwrap().bid.amount,
                        if h == 1 { 12 } else { 0 }
                    );
                    assert_eq!(model.records[0].status, 1);
                    assert_eq!(model.records[0].kind, 17);
                    assert_eq!(model.records[0].amount, 19989);
                    assert_eq!(
                        bidder.active,
                        frozen[r.body.auction().unwrap().bid.sequencer_index as usize].active
                    );
                    assert_eq!(
                        bidder.bid_balance + r.body.auction().unwrap().bid.amount,
                        frozen[r.body.auction().unwrap().bid.sequencer_index as usize].bid_balance
                    );
                    assert!(data["Withdrawals"].as_array().unwrap().is_empty());
                }
                ("TestFullBlockSystemWork.json.gz", 6) => {
                    let limit = rules.execution_parameters.target_gas_limit;
                    assert_eq!(decode_exact::<u64>(header[9]).unwrap(), limit);
                    assert_eq!(decode_exact::<u64>(header[10]).unwrap(), limit);
                    assert_eq!(
                        (model.records.len(), model.paid, model.penalty),
                        (64, 16, 0)
                    );
                    assert_eq!(e, 5);
                    assert_eq!(model.entities.len(), 34);
                    for (i, w) in model.records[16..32].iter().enumerate() {
                        assert_eq!((w.status, w.amount, w.entity), (4, 1, 2 + i as u64));
                    }
                    assert!(
                        model.records[32..48]
                            .iter()
                            .all(|r| (r.kind, r.status) == (8, 2))
                    );
                    assert!(
                        model.records[48..64]
                            .iter()
                            .all(|r| (r.kind, r.status) == (1, 2))
                    );
                }
                ("TestFullBlockSystemWork.json.gz", 7) => {
                    assert_eq!((model.records.len(), model.records[64].status), (65, 2));
                }
                ("TestFullPaymentPrefix.json.gz", 7) => {
                    assert_eq!(model.paid, 48);
                    assert!(model.queue.is_empty() && model.heap.is_empty());
                    assert!(model.records[..16].iter().all(|r| r.status == 2));
                    assert!(model.records[16..].iter().all(|r| r.status == 4));
                    assert!(model.entities.iter().all(|m| m.pending == 0));
                }
                _ => {}
            }
            let mut tree = NativeTree::new(bytes(&manifest["Instance"]), rows);
            model.sync(&mut tree);
            assert_eq!(
                tree.root(),
                r.header.consensus_root,
                "{name} H={}",
                r.header.height
            );
            parent = derive_block_id(HeaderRoot(Hash(r.header.tree_hash_root().0)))
                .0
                .0;
        }
    }
}
