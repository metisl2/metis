#[path = "../../test-support/archive.rs"]
mod archive;
use archive::Fixture;
#[path = "support/funds.rs"]
mod funds;

#[path = "support/hash.rs"]
mod hash;
use alloy_primitives::hex;
use alloy_rlp::{Encodable, Header, PayloadView, decode_exact, encode_list};
use hash::tagged;

#[path = "support/signature.rs"]
mod signing;
use metis_protocol::{
    BlockIDDomain, Hash, HeaderRoot, derive_block_id, keccak256,
    normal::{Bid, Head, Input, ReplayRecord},
    payload::{ObjectDescriptor, payload_commitment},
};
use serde_json::Value;
use signing::signature;
use ssz::{Decode, Encode};
use std::{collections::BTreeMap, path::Path, process::Command};
use tree_hash::TreeHash;

type Root = [u8; 32];
fn bytes(v: &Value) -> Vec<u8> {
    hex::decode(v.as_str().unwrap().trim_start_matches("0x")).unwrap()
}
fn rlp_list(mut raw: &[u8]) -> Vec<&[u8]> {
    let PayloadView::List(items) = Header::decode_raw(&mut raw).unwrap() else {
        panic!("expected RLP list");
    };
    assert!(raw.is_empty());
    items
}
fn rlp_bytes(mut raw: &[u8]) -> &[u8] {
    let bytes = Header::decode_bytes(&mut raw, false).unwrap();
    assert!(raw.is_empty());
    bytes
}
fn container(fields: &[Root]) -> Root {
    tree_hash::merkle_root(fields.as_flattened(), fields.len()).0
}
// Build the sparse tree bottom-up from authenticated Genesis leaves plus typed changes.
struct NativeTree {
    network: Vec<u8>,
    leaves: BTreeMap<Root, Root>,
    empty: Vec<Root>,
}
impl NativeTree {
    fn new(network: Vec<u8>, rows: &[Value]) -> Self {
        let mut empty = vec![tagged(b"METIS_STATE_EMPTY", &[&network])];
        for i in 0..256 {
            empty.push(tagged(b"METIS_STATE_NODE", &[&empty[i], &empty[i]]))
        }
        let mut t = Self {
            network,
            leaves: BTreeMap::new(),
            empty,
        };
        for r in rows {
            t.put(
                r["Namespace"].as_u64().unwrap() as u16,
                &bytes(&r["Key"]),
                bytes(&r["ValueRoot"]).try_into().unwrap(),
            );
        }
        t
    }
    fn put(&mut self, namespace: u16, key: &[u8], value: Root) {
        let ns = namespace.to_le_bytes();
        let path = tagged(b"METIS_STATE_KEY", &[&self.network, &ns, key]);
        let leaf = tagged(
            b"METIS_STATE_LEAF",
            &[&path, &ns, &1u16.to_le_bytes(), &value],
        );
        self.leaves.insert(path, leaf);
    }
    fn root(&self) -> Root {
        let mut current = self.leaves.clone();
        for (height, empty) in self.empty.iter().take(256).enumerate() {
            let byte = 31 - height / 8;
            let bit = 1 << (height % 8);
            let mut parents = BTreeMap::new();
            for (mut path, leaf) in current {
                let right = path[byte] & bit != 0;
                path[byte] &= !bit;
                let pair = parents.entry(path).or_insert([*empty; 2]);
                pair[usize::from(right)] = leaf;
            }
            current = parents
                .into_iter()
                .map(|(path, [l, r])| (path, tagged(b"METIS_STATE_NODE", &[&l, &r])))
                .collect();
        }
        current[&[0; 32]]
    }
}
fn vector(name: &str) -> Vec<u8> {
    static HISTORY: std::sync::LazyLock<Fixture> = std::sync::LazyLock::new(|| {
        Fixture::open(
            Path::new(env!("CARGO_MANIFEST_DIR"))
                .join("../../spec/testvectors/consensus-history.tar.gz"),
            std::env::var_os("METIS_MIXED_HISTORY").map(Into::into),
        )
        .unwrap()
    });
    HISTORY.read(name).unwrap()
}
// Check the frozen development Open against the last committed CL and EL times.
fn verify_open_context(
    r: &ReplayRecord,
    profile: &Value,
    plan_root: Root,
    parent_time: u64,
    execution_time: u64,
) {
    let o = &r.open;
    assert_eq!(
        o.protocol_profile.as_slice(),
        bytes(&profile["ProtocolProfileID"])
    );
    assert_eq!(
        o.execution_profile.as_slice(),
        bytes(&profile["ExecutionProfileID"])
    );
    assert_eq!(o.publication_plan, plan_root);
    assert_eq!(o.parent.time, parent_time);
    assert!(o.open_time >= parent_time && o.attempt > 0);
    assert_eq!(o.execution_time, (execution_time + 1).max(o.open_time));
    assert_eq!(o.bid_deadline, o.open_time + 2);
    assert_eq!(o.selection_deadline, o.bid_deadline + 1);
    assert_eq!(o.reveal_window, 2);
    assert_eq!(o.pacing, 1);
    assert_eq!(o.max_candidate_bytes, 1 << 20);
    assert_eq!(
        o.height_context,
        tagged(
            b"METIS_HEIGHT_CONTEXT",
            &[
                &o.parent.as_ssz_bytes(),
                &o.protocol_profile,
                &o.execution_profile
            ]
        )
    );
    assert_eq!(r.header.instance, o.instance);
    assert_eq!(r.header.protocol_profile, o.protocol_profile);
    assert_eq!(r.header.execution_profile, o.execution_profile);
}
fn verify_recovery(
    r: &ReplayRecord,
    selection: Root,
    auction: Root,
    validator: &[u8],
) -> Result<u64, &'static str> {
    let o = &r.open;
    let mut start = r.selection.signed_time;
    let mut deadline = r.selection.reveal_deadline;
    if let Some(s) = r.body.recovery.actual_recovery_notice() {
        let n = s.notice();
        assert_eq!(n.network_instance_id, o.instance);
        assert_eq!(n.parent_consensus_block_id, o.parent.block_id);
        assert_eq!(n.h, o.height);
        if n.selection_id != selection {
            return Err("notice differs from selected context");
        }
        assert_eq!(n.auction_id, auction);
        assert_eq!(n.source_protocol_profile_id, o.protocol_profile);
        assert_eq!(n.recovery_round, r.body.recovery.decision_recovery_round());
        assert_eq!(n.reason_code, 1);
        assert!(n.notice_time >= r.selection.signed_time);
        assert_eq!(n.window_start, n.notice_time + 1);
        assert_eq!(
            n.frozen_recovery_parameters_id,
            tagged(
                b"METIS_RECOVERY_PARAMETERS",
                &[&1u64.to_le_bytes(), &o.reveal_window.to_le_bytes()]
            )
        );
        start = n.window_start;
        deadline = n.window_start + o.reveal_window;
        assert_eq!(n.reveal_deadline, deadline);
        let valid = signing::verifies(
            b"METIS_RECOVERY_NOTICE_SIGN",
            n.tree_hash_root().0,
            s.original_height_validator_signature(),
            validator,
        );
        if !valid {
            return Err("wrong signer for METIS_RECOVERY_NOTICE_SIGN");
        }
    }
    if r.header.time < start {
        return Err("result before authorized window");
    }
    if r.header.kind == 2 && r.header.time < deadline {
        return Err("missing timely delivery judgment");
    }
    Ok(deadline)
}

struct Member {
    bond: u64,
    jailed_until: u64,
    restricted: bool,
    earned: u64,
    key: Vec<u8>,
    beneficiary: Vec<u8>,
}

fn check_jail(open: u64, until: u64) -> Result<(), &'static str> {
    if open < until {
        return Err("sequencer jailed at open");
    }
    Ok(())
}

// Both histories use the same signed auction format. Eligibility and keys come
// from the caller's independently reconstructed parent member table.
fn verify_bid_set<'a>(
    r: &ReplayRecord,
    validator: &[u8],
    eligible_key: impl Fn(&Bid) -> Result<&'a [u8], &'static str>,
) -> Result<Root, &'static str> {
    let o = &r.open;
    let b = &r.bid;
    if !signing::verifies(
        b"METIS_OPEN_SIGN",
        o.tree_hash_root().0,
        &r.open_signature,
        validator,
    ) {
        return Err("wrong Open signer");
    }
    let build = tagged(b"METIS_BUILD_CONTEXT", &[&o.as_ssz_bytes()]);
    let auction = tagged(
        b"METIS_AUCTION_ID",
        &[
            &o.instance,
            &o.height.to_le_bytes(),
            &o.parent.block_id,
            &o.attempt.to_le_bytes(),
            &build,
        ],
    );
    let packet = |bid: &Bid, sig: &[u8; 3309], desc: ObjectDescriptor| {
        assert_eq!(bid.auction_id, auction);
        assert_eq!((desc.object_type, desc.codec_version), (1, 1));
        if !(1..=o.max_candidate_bytes).contains(&desc.original_length) {
            return Err("invalid candidate descriptor length");
        }
        assert_eq!(bid.payload, payload_commitment(Hash(auction), desc, &[]).0);
        if !signing::verifies(
            b"METIS_BID_SIGN",
            bid.tree_hash_root().0,
            sig,
            eligible_key(bid)?,
        ) {
            return Err("wrong Bid signer");
        }
        Ok(tagged(b"METIS_BID_ID", &[&bid.tree_hash_root().0]))
    };
    let winner = packet(b, &r.bid_signature, r.descriptor)?;
    let mut packets = vec![winner];
    let mut previous = b;
    let mut bidders = std::collections::BTreeSet::from([b.sequencer_index]);
    for other in &r.other_bids {
        assert!(bidders.insert(other.bid.sequencer_index));
        assert!(
            previous.amount > other.bid.amount
                || previous.amount == other.bid.amount
                    && previous.sequencer_index < other.bid.sequencer_index
        );
        packets.push(packet(&other.bid, &other.signature, other.descriptor)?);
        previous = &other.bid;
    }
    let set = tree_hash::mix_in_length(
        &tree_hash::merkle_root(packets.as_flattened(), 16),
        packets.len(),
    )
    .0;
    assert_eq!(r.selection.auction_id, auction);
    assert!((o.bid_deadline..=o.selection_deadline).contains(&r.selection.signed_time));
    assert_eq!(
        r.selection.reveal_deadline,
        r.selection.signed_time + o.reveal_window
    );
    assert!(r.header.time >= r.selection.signed_time && r.header.time > o.parent.time);
    assert_eq!(r.selection.winning_bid, winner);
    assert_eq!(r.selection.bid_set_root, set);
    assert_eq!(r.body.bid_set_root, set);
    Ok(auction)
}

// Each row names a signed record and its expected kind, predicate, recovery round and winner.
fn replay_native_history(steps: &[(&str, u8, u8, u64, u64)]) -> Head {
    replay_history(steps, false, NetworkCase::Fixture)
}

fn source_vector(name: &str) -> Vec<u8> {
    static HISTORY: std::sync::LazyLock<Fixture> = std::sync::LazyLock::new(|| {
        Fixture::open(
            Path::new(env!("CARGO_MANIFEST_DIR"))
                .join("../../spec/testvectors/source-history.tar.gz"),
            std::env::var_os("METIS_REPLAY_HISTORY_DIR").map(Into::into),
        )
        .unwrap()
    });
    HISTORY.read(name).unwrap()
}

#[derive(Clone, Copy, PartialEq)]
enum NetworkCase {
    Fixture,
    Transfer,
    Funds,
    Auction,
    Snapshot,
}

fn replay_history(steps: &[(&str, u8, u8, u64, u64)], source: bool, case: NetworkCase) -> Head {
    let live = !matches!(case, NetworkCase::Fixture | NetworkCase::Snapshot);
    let snapshot = case == NetworkCase::Snapshot;
    let read = |name: &str| {
        if source {
            source_vector(name)
        } else {
            vector(name)
        }
    };
    let json = |name: &str, sample: &str| -> Value {
        if source || snapshot {
            serde_json::from_slice(&read(name)).unwrap()
        } else {
            serde_json::from_str(sample).unwrap()
        }
    };
    let m = json(
        "manifest.json",
        include_str!("../../../spec/genesis/manifest.json"),
    );
    let genesis = json(
        "commitments.json",
        include_str!("../../../spec/genesis/commitments.json"),
    );
    let rows: Vec<Value> = serde_json::from_value(json(
        "genesis_state.json",
        include_str!("../../../spec/testvectors/genesis_state.json"),
    ))
    .unwrap();
    let authority = json(
        "authority.json",
        include_str!("../../../spec/genesis/authority.json"),
    );
    let initial = metis_protocol::l1::authenticate(
        &authority,
        &json(
            "evidence.json",
            include_str!("../../../spec/genesis/evidence.json"),
        ),
    )
    .unwrap();
    let mut members: Vec<_> = m["Sequencers"]
        .as_array()
        .unwrap()
        .iter()
        .map(|member| Member {
            bond: member["BondGwei"].as_u64().unwrap(),
            jailed_until: 0,
            restricted: false,
            earned: 0,
            key: bytes(&member["Key"]),
            beneficiary: bytes(&member["Beneficiary"]),
        })
        .collect();
    let mut validator_claim = 0u64;
    let mut pending = 0u64;
    let mut pool = m["RewardPoolGwei"].as_u64().unwrap();
    let econ = &m["Economics"];
    let reward = econ["FixedRewardGwei"].as_u64().unwrap();
    let slash = econ["SlashGwei"].as_u64().unwrap();
    let network = bytes(&m["Instance"]);
    let validator = bytes(&m["Validator"]["Key"]);
    let mut tree = NativeTree::new(network.clone(), &rows);
    assert_eq!(
        tree.root().as_slice(),
        bytes(&genesis["ConsensusStateRoot"])
    );
    let profile: Value =
        serde_json::from_str(include_str!("../../../genesis/profile.json")).unwrap();
    let domain = BlockIDDomain(Hash(bytes(&profile["BlockIDDomain"]).try_into().unwrap()));
    let anchor = rows.iter().find(|row| row["Namespace"] == 9).unwrap();
    let version = bytes(&profile["AuthenticationVersion"]).try_into().unwrap();
    let mut published = initial.value_root(&authority, version).unwrap();
    assert_eq!(published.as_slice(), bytes(&anchor["ValueRoot"]));
    let successor = source.then(|| {
        metis_protocol::l1::successor(
            &authority,
            &initial,
            &serde_json::from_slice(&read("1.history.json")).unwrap(),
        )
        .unwrap()
    });
    let second = successor.as_ref().map(|parent| {
        metis_protocol::l1::successor(
            &authority,
            parent,
            &serde_json::from_slice(&read("2.history.json")).unwrap(),
        )
        .unwrap()
    });
    let mut parent_time = initial.time;
    let mut execution_time = parent_time;
    let mut parent: Root = bytes(&genesis["GenesisBlockID"]).try_into().unwrap();
    let mut execution_hash: Root = bytes(&genesis["ExecutionBlockHash"]).try_into().unwrap();
    let mut execution_root: Root = bytes(&genesis["ExecutionStateRoot"]).try_into().unwrap();
    let mut e = 0;
    let mut vault = num_bigint::BigUint::default();
    let expected_transfer =
        hex::decode("85f35eb30b6251c0434f75cb7b124facbf0fa93c22c348e123c3de193448a0dc").unwrap();
    let mut saw_transfer = false;
    let mut da_authority = funds::Authority::new(&m);
    for (i, &(entry, kind, predicate, round, winner_index)) in steps.iter().enumerate() {
        let h = i as u64 + 1;
        let encoded = read(&format!("{h}.witness.rlp"));
        let native = metis_protocol::native::NativeParent::open(
            metis_protocol::NetworkInstanceID(Hash(network.as_slice().try_into().unwrap())),
            Hash(tree.root()),
            &encoded,
        )
        .unwrap();
        let raw = read(entry);
        let r = ReplayRecord::from_ssz_bytes(&raw).unwrap();
        assert_eq!(r.as_ssz_bytes(), raw);
        let o = &r.open;
        let hdr = &r.header;
        let b = &r.bid;
        let body = &r.body;
        assert_eq!(
            (
                hdr.kind,
                body.predicate,
                body.recovery.decision_recovery_round(),
                b.sequencer_index
            ),
            (kind, predicate, round, winner_index),
            "{entry}"
        );
        if snapshot && h > 2 {
            let w = rlp_list(&encoded);
            let parent_head = rlp_list(w[0]);
            assert_eq!(decode_exact::<u64>(parent_head[0]).unwrap(), h - 1);
            assert_eq!(decode_exact::<u64>(parent_head[1]).unwrap(), e);
            assert_eq!(decode_exact::<u64>(parent_head[2]).unwrap(), parent_time);
            for (index, expected) in [parent, tree.root(), execution_hash, execution_root]
                .iter()
                .enumerate()
            {
                assert_eq!(rlp_bytes(parent_head[index + 3]), expected);
            }
            let el = rlp_list(w[3]);
            let headers = rlp_list(el[0]);
            let mut hash = execution_hash;
            for &header in &headers {
                assert_eq!(keccak256(header).0, hash);
                hash = rlp_bytes(rlp_list(header)[0]).try_into().unwrap();
            }
            assert!(!headers.is_empty());
            if h == 3 {
                let anchor: Value = serde_json::from_slice(&read("accepted.json")).unwrap();
                let head = &anchor["verified"];
                assert_eq!(head["H"], h - 1);
                assert_eq!(head["E"], e);
                for (field, expected) in [
                    ("BlockID", parent),
                    ("ConsensusRoot", tree.root()),
                    ("ExecutionHash", execution_hash),
                    ("ExecutionRoot", execution_root),
                ] {
                    assert_eq!(bytes(&head[field]), expected);
                }
            }
        }
        if entry == "1.ssz" {
            assert_eq!((o.attempt, b.amount), (2, 80));
            assert_eq!(r.other_bids.len(), 1);
            let runner_up = &r.other_bids[0].bid;
            assert_eq!((runner_up.sequencer_index, runner_up.amount), (2, 80));
        }
        if source {
            let parent = [
                &initial,
                successor.as_ref().unwrap(),
                second.as_ref().unwrap(),
            ]
            .into_iter()
            .find(|a| a.value_root(&authority, version).unwrap() == published)
            .unwrap();
            let da = &m["DA"];
            let param = |k: &str| da[k].as_u64().unwrap();
            let price = metis_protocol::fees::price(
                &parent.base_fee,
                &parent.blob_fee,
                [param("BlobWeight"), param("ExecutionWeight")],
                param("Rate"),
                param("Minimum"),
                param("Maximum"),
            );
            assert_eq!(price, num_bigint::BigUint::from(body.da_gas_price));
        }
        let planned = if live && h > 2 {
            second.as_ref().filter(|a| {
                a.value_root(&authority, version).unwrap() == o.publication_plan
                    && published != o.publication_plan
            })
        } else {
            match h {
                1 => successor.as_ref(),
                2..=4 => second.as_ref(),
                _ => None,
            }
        };
        let plan = planned
            .map(|a| a.value_root(&authority, version).unwrap())
            .unwrap_or(published);
        verify_open_context(&r, &profile, plan, parent_time, execution_time);
        assert_eq!(o.parent.h, h - 1);
        assert_eq!(o.parent.block_id, parent);
        assert_eq!(hdr.parent_id, parent);
        assert_eq!(hdr.parent_root, tree.root());
        assert_eq!(o.parent.consensus_root, hdr.parent_root);
        assert_eq!(o.height, h);
        assert_eq!(hdr.height, h);
        assert_eq!(hdr.slot, h);
        assert_eq!(o.instance.as_slice(), network);
        assert_eq!(o.parent.e, e);
        assert_eq!(o.parent.execution_hash, execution_hash);
        assert_eq!(o.parent.execution_root, execution_root);
        assert_eq!(body.open_root, o.tree_hash_root().0);
        let bidder_key = |bid: &Bid, open_time| -> Result<&[u8], &'static str> {
            let member = &members[usize::try_from(bid.sequencer_index).unwrap() - 1];
            assert!(bid.amount > 0 && bid.amount <= m["MaxBidGwei"].as_u64().unwrap());
            assert!(
                member.bond >= m["MinBondGwei"].as_u64().unwrap() + bid.amount
                    && !member.restricted
            );
            check_jail(open_time, member.jailed_until)?;
            Ok(&member.key)
        };
        r.authenticate_result(
            &Head {
                h: h - 1,
                e,
                time: parent_time,
                block_id: parent,
                consensus_root: tree.root(),
                execution_hash,
                execution_root,
            },
            network.as_slice().try_into().unwrap(),
            bytes(&profile["ProtocolProfileID"]).try_into().unwrap(),
            bytes(&profile["ExecutionProfileID"]).try_into().unwrap(),
            native.validator(),
            |bid| native.bidder(bid, o.open_time),
        )
        .unwrap();
        assert_eq!(
            native
                .apply(
                    &r,
                    &[],
                    [0; 20],
                    (hdr.kind == 1 && published != plan).then_some(plan),
                    None,
                )
                .unwrap()
                .root
                .0,
            hdr.consensus_root
        );
        if !live && hdr.kind == 1 && members[(b.sequencer_index - 1) as usize].jailed_until != 0 {
            assert_eq!(
                verify_bid_set(&r, &validator, |bid| bidder_key(bid, o.open_time - 1)),
                Err("sequencer jailed at open")
            );
        }
        let auction = verify_bid_set(&r, &validator, |bid| bidder_key(bid, o.open_time)).unwrap();
        signature(
            b"METIS_SELECTION_SIGN",
            r.selection.tree_hash_root().0,
            &r.selection_signature,
            &validator,
        );
        let selection = r.selection.id();
        assert_eq!(body.selection_root, selection);
        let deadline = verify_recovery(&r, selection, auction, &validator).unwrap();
        let member = &mut members[(b.sequencer_index - 1) as usize];
        let key = b.sequencer_index.to_le_bytes();
        if hdr.kind != 2 {
            assert_eq!(r.descriptor, ObjectDescriptor::new(1, 1, &r.original_input))
        }
        assert_eq!(b.payload, body.payload);
        match hdr.kind {
            1 => {
                if !live && member.jailed_until != 0 {
                    assert_eq!(o.open_time, member.jailed_until, "first bid at jail expiry");
                }
                assert_eq!(body.predicate, 0);
                let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                assert_eq!(input.bid_gwei, b.amount);
                member.bond -= b.amount;
                validator_claim += b.amount;
                tree.put(
                    1,
                    &bytes(&m["Validator"]["Beneficiary"]),
                    container(&[validator_claim.tree_hash_root().0, [0; 32]]),
                );
                if reward > 0 && pool >= reward {
                    pool -= reward;
                    member.earned += reward;
                    tree.put(
                        2,
                        &[key.as_slice(), &member.beneficiary].concat(),
                        container(&[member.earned.tree_hash_root().0, [0; 32]]),
                    );
                }
                if source || snapshot {
                    let raw = read(&format!("{h}.header.rlp"));
                    assert_eq!(keccak256(&raw).0, hdr.execution_hash);
                    let header = rlp_list(&raw);
                    assert_eq!(rlp_bytes(header[0]), execution_hash);
                    assert_eq!(rlp_bytes(header[2]), input.coinbase);
                    assert_eq!(rlp_bytes(header[13]), input.random);
                    assert_eq!(rlp_bytes(header[3]), hdr.execution_root);
                    assert_eq!(decode_exact::<u64>(header[8]).unwrap(), e + 1);
                    assert_eq!(decode_exact::<u64>(header[11]).unwrap(), o.execution_time);
                    assert_eq!(rlp_bytes(header[19]), parent);
                    assert_eq!(decode_exact::<u64>(header[22]).unwrap(), h);
                    let transactions: Vec<&[u8]> =
                        input.transactions.iter().map(|tx| &tx[..]).collect();
                    assert_eq!(
                        rlp_bytes(header[4]),
                        alloy_trie::root::ordered_trie_root_encoded(&transactions).as_slice()
                    );
                    let bal = read(&format!("{h}.bal.rlp"));
                    assert_eq!(keccak256(&bal).0.as_slice(), rlp_bytes(header[21]));
                    let receipts = if case == NetworkCase::Funds || snapshot {
                        let values: Vec<Value> =
                            serde_json::from_slice(&read(&format!("{h}.receipts.json"))).unwrap();
                        let receipts: Vec<_> = values.iter().map(bytes).collect();
                        assert_eq!(receipts.len(), transactions.len());
                        assert_eq!(
                            alloy_trie::root::ordered_trie_root_encoded(&receipts).as_slice(),
                            rlp_bytes(header[5])
                        );
                        receipts
                    } else {
                        Vec::new()
                    };
                    if live && !transactions.is_empty() {
                        let vault_address = bytes(&profile["SystemAddresses"]["L2DAFeeVault"]);
                        let rows = rlp_list(&bal);
                        let row = rows
                            .into_iter()
                            .map(rlp_list)
                            .find(|r| rlp_bytes(r[0]) == vault_address)
                            .unwrap();
                        let balances = rlp_list(row[3]);
                        for (index, raw) in transactions.iter().enumerate() {
                            if keccak256(raw).0.as_slice() == expected_transfer {
                                assert!(h > 2 && !saw_transfer);
                                assert_eq!(
                                    r.bid.sequencer_index, 2,
                                    "local submitting sequencer won"
                                );
                                assert_eq!(metis_protocol::fees::meter(raw).unwrap(), 128);
                                saw_transfer = true;
                            }
                            vault += num_bigint::BigUint::from(
                                metis_protocol::fees::meter(raw).unwrap(),
                            ) * body.da_gas_price;
                            if case == NetworkCase::Funds {
                                da_authority.apply(&profile, raw, &receipts[index], &mut vault);
                            }
                            let change = rlp_list(balances[index]);
                            assert_eq!(decode_exact::<u64>(change[0]).unwrap(), index as u64 + 1);
                            assert_eq!(
                                num_bigint::BigUint::from_bytes_be(rlp_bytes(change[1])),
                                vault
                            );
                        }
                    }
                    if !snapshot && (!live || h == 1) {
                        let recipient = bytes(&m["LiquidRecipient"]);
                        let fields: [&dyn Encodable; 2] = [&recipient.as_slice(), &e];
                        let mut create = Vec::new();
                        encode_list::<_, dyn Encodable>(&fields, &mut create);
                        let reader = keccak256(&create).0;
                        let row = rlp_list(&bal)
                            .into_iter()
                            .map(rlp_list)
                            .find(|row| rlp_bytes(row[0]) == &reader[12..])
                            .unwrap();
                        let writes = rlp_list(rlp_list(row[1])[0]);
                        assert_eq!(decode_exact::<u64>(writes[0]).unwrap(), 0);
                        let change = rlp_list(rlp_list(writes[1])[0]);
                        assert_eq!(decode_exact::<u64>(change[0]).unwrap(), 1);
                        let expected = if h == 1 {
                            initial.state
                        } else {
                            successor.as_ref().unwrap().state
                        };
                        assert_eq!(
                            alloy_primitives::U256::from_be_slice(rlp_bytes(change[1]))
                                .to_be_bytes::<32>(),
                            expected
                        );
                    }
                }
                if plan != published {
                    tree.put(9, &[], plan);
                    published = plan;
                }
                pending = 0;
                e += 1;
                assert!(hdr.time >= o.execution_time);
                execution_time = o.execution_time;
                execution_hash = b.execution_hash;
                execution_root = hdr.execution_root;
            }
            2 => {
                assert_eq!(body.predicate, 0);
                assert!(r.original_input.is_empty());
                assert!(r.selection.reveal_deadline < deadline);
                if case == NetworkCase::Auction && h > 2 {
                    assert!(hdr.time > deadline);
                } else {
                    assert_eq!(
                        hdr.time, deadline,
                        "round-one absence at the closing boundary"
                    );
                }
                member.jailed_until = hdr.time + econ["JailSeconds"].as_u64().unwrap();
            }
            3 => {
                match body.predicate {
                    1 => {
                        assert_eq!(r.original_input.len() as u64, o.max_candidate_bytes);
                        assert_eq!(
                            Input::from_ssz_bytes(&r.original_input).unwrap_err(),
                            ssz::DecodeError::OffsetOutOfBounds(u32::MAX as usize)
                        );
                    }
                    2 => {
                        let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                        assert_eq!(input.as_ssz_bytes().as_slice(), &r.original_input[..]);
                        assert_eq!(input.bid_gwei, b.amount);
                        assert_eq!(input.transactions.len(), 4);
                        let raw_header = read(&format!("{h}.candidate-header.rlp"));
                        let candidate = rlp_list(&raw_header);
                        assert_eq!(rlp_bytes(candidate[0]), execution_hash);
                        assert_eq!(rlp_bytes(candidate[19]), parent);
                        assert_eq!(decode_exact::<u64>(candidate[8]).unwrap(), e + 1);
                        assert_eq!(
                            decode_exact::<u64>(candidate[11]).unwrap(),
                            o.execution_time
                        );
                        assert_eq!(rlp_bytes(candidate[2]), input.coinbase);
                        assert_eq!(rlp_bytes(candidate[13]), input.random);
                        let transactions: Vec<&[u8]> =
                            input.transactions.iter().map(|tx| &tx[..]).collect();
                        assert_eq!(
                            rlp_bytes(candidate[4]),
                            alloy_trie::root::ordered_trie_root_encoded(&transactions).as_slice()
                        );
                        assert_ne!(
                            keccak256(&raw_header).0,
                            b.execution_hash,
                            "candidate matches signed bid"
                        );
                    }
                    _ => panic!("unregistered predicate"),
                }
                member.bond -= slash;
                pending += slash;
                member.restricted = true;
            }
            _ => panic!("unknown result"),
        }
        tree.put(
            5,
            &key,
            container(&[
                member.bond.tree_hash_root().0,
                0u64.tree_hash_root().0,
                true.tree_hash_root().0,
            ]),
        );
        tree.put(
            11,
            &key,
            container(&[
                member.jailed_until.tree_hash_root().0,
                member.restricted.tree_hash_root().0,
                (member.restricted && member.bond < m["MinBondGwei"].as_u64().unwrap())
                    .tree_hash_root()
                    .0,
                false.tree_hash_root().0,
            ]),
        );
        tree.put(
            7,
            &[],
            container(&[
                members
                    .iter()
                    .map(|member| member.bond)
                    .sum::<u64>()
                    .tree_hash_root()
                    .0,
                pool.tree_hash_root().0,
                pending.tree_hash_root().0,
                [0; 32],
            ]),
        );
        assert_eq!(hdr.consensus_root, tree.root());
        assert_eq!(hdr.execution_height, e);
        assert_eq!(hdr.execution_root, execution_root);
        assert_eq!(hdr.execution_hash, execution_hash);
        assert_eq!(body.execution_hash, execution_hash);
        assert_eq!(body.unsigned().root().0, hdr.body_root);
        signature(
            b"METIS_BLOCK_SIGN",
            hdr.tree_hash_root().0,
            &r.signature,
            &validator,
        );
        parent = derive_block_id(HeaderRoot(Hash(hdr.tree_hash_root().0)), domain)
            .0
            .0;
        parent_time = hdr.time;
    }
    if case == NetworkCase::Funds {
        da_authority.check_final();
    }
    assert!(
        case != NetworkCase::Transfer || saw_transfer,
        "missing sequencer-local transfer"
    );
    Head {
        h: steps.len() as u64,
        e,
        time: parent_time,
        block_id: parent,
        consensus_root: tree.root(),
        execution_hash,
        execution_root,
    }
}

#[test]
fn independent_native_transitions() {
    let final_head = replay_native_history(&[
        ("1.ssz", 1, 0, 0, 1),
        ("2.ssz", 2, 0, 1, 2),
        ("3.ssz", 3, 1, 0, 1),
        ("4.ssz", 1, 0, 0, 2),
        ("5.ssz", 3, 2, 0, 2),
    ]);
    let head: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/consensus-head.json"
    ))
    .unwrap();
    assert_eq!(final_head.block_id.as_slice(), bytes(&head["BlockID"]));
    assert_eq!(head["H"], final_head.h);
    assert_eq!(head["E"], final_head.e);
    assert_eq!(head["Time"], final_head.time);
    assert_eq!(
        final_head.consensus_root.as_slice(),
        bytes(&head["ConsensusRoot"])
    );
    assert_eq!(
        final_head.execution_hash.as_slice(),
        bytes(&head["ExecutionHash"])
    );
    assert_eq!(
        final_head.execution_root.as_slice(),
        bytes(&head["ExecutionRoot"])
    );
    assert_eq!(final_head.e, 2);
}

#[test]
#[ignore = "requires a finalized snapshot recovery archive"]
fn finalized_snapshot_interval() {
    let head = replay_history(
        &[
            ("1.ssz", 1, 0, 0, 1),
            ("2.ssz", 2, 0, 1, 2),
            ("3.ssz", 3, 1, 0, 1),
            ("4.ssz", 1, 0, 0, 2),
            ("5.ssz", 3, 2, 0, 2),
        ],
        false,
        NetworkCase::Snapshot,
    );
    let expected: Value = serde_json::from_slice(&vector("head.json")).unwrap();
    assert_eq!(expected["H"], head.h);
    assert_eq!(expected["E"], head.e);
    assert_eq!(bytes(&expected["BlockID"]), head.block_id);
    assert_eq!(bytes(&expected["ConsensusRoot"]), head.consensus_root);
    assert_eq!(bytes(&expected["ExecutionRoot"]), head.execution_root);
    assert_eq!(bytes(&expected["ExecutionHash"]), head.execution_hash);
}

#[test]
fn recovery_absence_boundaries() {
    let mut record = ReplayRecord::from_ssz_bytes(&vector("2.ssz")).unwrap();
    let manifest: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/manifest.json")).unwrap();
    let validator = bytes(&manifest["Validator"]["Key"]);
    let selection = record.selection.id();
    let auction = record.bid.auction_id;
    let notice = record
        .body
        .recovery
        .actual_recovery_notice()
        .unwrap()
        .notice();
    let (start, end) = (notice.window_start, notice.reveal_deadline);
    assert_eq!(
        verify_recovery(&record, selection, auction, &validator),
        Ok(end)
    );
    let sequencer = bytes(&manifest["Sequencers"][0]["Key"]);
    assert_eq!(
        verify_recovery(&record, selection, auction, &sequencer),
        Err("wrong signer for METIS_RECOVERY_NOTICE_SIGN")
    );
    let mut foreign = selection;
    foreign[0] ^= 1;
    assert_eq!(
        verify_recovery(&record, foreign, auction, &validator),
        Err("notice differs from selected context")
    );
    for (time, reason) in [
        (start - 1, "result before authorized window"),
        (end - 1, "missing timely delivery judgment"),
    ] {
        record.header.time = time;
        assert_eq!(
            verify_recovery(&record, selection, auction, &validator),
            Err(reason)
        );
    }
}

#[test]
fn successive_recovery_rounds() {
    let head = replay_native_history(&[("round-2-normal.ssz", 1, 0, 2, 1)]);
    assert_eq!((head.h, head.e), (1, 1));
}

#[path = "support/requests.rs"]
mod requests;

#[test]
fn publication_history() {
    let h = replay_history(
        &[
            ("1.ssz", 1, 0, 0, 1),
            ("2.ssz", 2, 0, 1, 2),
            ("3.ssz", 3, 1, 0, 1),
            ("4.ssz", 1, 0, 0, 2),
            ("5.ssz", 3, 2, 0, 2),
        ],
        true,
        NetworkCase::Fixture,
    );
    let authority: Value = serde_json::from_slice(&source_vector("authority.json")).unwrap();
    if authority["lightClient"]["GloasVersion"].is_string() {
        let initial = metis_protocol::l1::authenticate(
            &authority,
            &serde_json::from_slice(&source_vector("evidence.json")).unwrap(),
        )
        .unwrap();
        let transition: Value =
            serde_json::from_slice(&source_vector("transition.history.json")).unwrap();
        let mixed = metis_protocol::l1::successor(&authority, &initial, &transition).unwrap();
        assert_eq!(transition["Evidence"]["light"]["version"], "gloas");
        assert_eq!(mixed.fork_version, initial.fork_version);
        let first = metis_protocol::l1::successor(
            &authority,
            &initial,
            &serde_json::from_slice(&source_vector("1.history.json")).unwrap(),
        )
        .unwrap();
        assert_ne!(mixed.fork_version, first.fork_version);
        let bid: Value = serde_json::from_slice(&source_vector("bid.json")).unwrap();
        let mut second: Value = serde_json::from_slice(&source_vector("2.history.json")).unwrap();
        let proof =
            &mut second["Evidence"]["light"]["data"]["finalized_header"]["execution_block_hash"];
        assert_eq!(*proof, bid["parent_block_hash"]);
        *proof = bid["block_hash"].clone();
        assert!(metis_protocol::l1::successor(&authority, &first, &second).is_err());
    }
    let expected: Value = serde_json::from_slice(&source_vector("head.json")).unwrap();
    assert_eq!(h.block_id.as_slice(), bytes(&expected["BlockID"]));
}

#[test]
fn replaceable_finality_evidence() {
    let json = |name: &str| serde_json::from_slice::<Value>(&source_vector(name)).unwrap();
    let auth = json("authority.json");
    let parent = metis_protocol::l1::authenticate(&auth, &json("evidence.json")).unwrap();
    let original = json("1.history.json");
    let other = json("1.alternate.history.json");
    assert_ne!(
        original["Evidence"]["light"]["data"]["signature_slot"],
        other["Evidence"]["light"]["data"]["signature_slot"]
    );
    let target = metis_protocol::l1::successor(&auth, &parent, &original).unwrap();
    assert_eq!(
        target,
        metis_protocol::l1::successor(&auth, &parent, &other).unwrap()
    );
    for path in [
        "/Execution/0/stateRoot",
        "/Beacon/0/body_root",
        "/Evidence/header/stateRoot",
        "/Evidence/light/data/finality_branch/0",
    ] {
        let mut h = original.clone();
        *h.pointer_mut(path).unwrap() = serde_json::json!(format!("0x{}", "ff".repeat(32)));
        assert!(
            metis_protocol::l1::successor(&auth, &parent, &h).is_err(),
            "{path}"
        );
    }
}

/// Replay the archived prefix and each live auction in a running-network export.
#[test]
#[ignore = "requires the five-process devnet export"]
fn distributed_history() {
    check_distributed_history(NetworkCase::Transfer);
}

#[test]
#[ignore = "requires public Full funds export"]
fn funds_history() {
    check_distributed_history(NetworkCase::Funds);
}

fn check_distributed_history(case: NetworkCase) {
    let expected: Value = serde_json::from_slice(&source_vector("head.json")).unwrap();
    let height = expected["H"].as_u64().unwrap();
    assert!(height >= 3);
    let files: Vec<_> = (1..=height).map(|h| format!("{h}.ssz")).collect();
    let steps: Vec<_> = files
        .iter()
        .enumerate()
        .map(|(i, file)| {
            let r = ReplayRecord::from_ssz_bytes(&source_vector(file)).unwrap();
            let (kind, round) = if i == 1 {
                (2, 1)
            } else {
                (1, r.body.recovery.decision_recovery_round())
            };
            (file.as_str(), kind, 0, round, r.bid.sequencer_index)
        })
        .collect();
    let h = replay_history(&steps, true, case);
    assert_eq!(h.block_id.as_slice(), bytes(&expected["BlockID"]));
    assert_eq!(h.e, expected["E"].as_u64().unwrap());
    assert_eq!(
        h.consensus_root.as_slice(),
        bytes(&expected["ConsensusRoot"])
    );
    assert_eq!(
        h.execution_root.as_slice(),
        bytes(&expected["ExecutionRoot"])
    );
    assert_eq!(
        h.execution_hash.as_slice(),
        bytes(&expected["ExecutionHash"])
    );
}

/// Process fault scenarios use the rounds observed by Full before installation.
#[test]
#[ignore = "requires seven-process auction export"]
fn active_auction_history() {
    let observed: [Value; 3] =
        serde_json::from_slice(&source_vector("observed-auctions.json")).unwrap();
    let rounds = observed.map(|reference| {
        let h = reference["Height"].as_u64().unwrap();
        let r = ReplayRecord::from_ssz_bytes(&source_vector(&format!("{h}.ssz"))).unwrap();
        assert_eq!(
            r.selection.auction_id.as_slice(),
            bytes(&reference["Auction"])
        );
        let selection = r.selection.id();
        assert_eq!(selection.as_slice(), bytes(&reference["Selection"]));
        let round = reference["Round"].as_u64().unwrap();
        assert!(round > 0);
        round
    });
    let head = replay_history(
        &[
            ("1.ssz", 1, 0, 0, 1),
            ("2.ssz", 2, 0, 1, 2),
            ("3.ssz", 1, 0, rounds[0], 1),
            ("4.ssz", 3, 1, rounds[1], 1),
            ("5.ssz", 2, 0, rounds[2], 2),
        ],
        true,
        NetworkCase::Auction,
    );
    let expected: Value = serde_json::from_slice(&source_vector("head.json")).unwrap();
    assert_eq!((head.h, head.e), (5, 2));
    assert_eq!(head.block_id.as_slice(), bytes(&expected["BlockID"]));
    assert_eq!(
        head.consensus_root.as_slice(),
        bytes(&expected["ConsensusRoot"])
    );
    assert_eq!(
        head.execution_hash.as_slice(),
        bytes(&expected["ExecutionHash"])
    );
    assert_eq!(
        head.execution_root.as_slice(),
        bytes(&expected["ExecutionRoot"])
    );
}

#[test]
fn active_auction_reference() {
    #[derive(ssz_derive::Encode)]
    struct Reference {
        height: u64,
        auction: Root,
        selection: Root,
        round: u64,
    }
    let v: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/public-wire.json")).unwrap();
    let a = &v["active"];
    let reference = Reference {
        height: a["height"].as_u64().unwrap(),
        auction: bytes(&a["auction"]).try_into().unwrap(),
        selection: bytes(&a["selection"]).try_into().unwrap(),
        round: a["round"].as_u64().unwrap(),
    };
    let raw = reference.as_ssz_bytes();
    #[derive(ssz_derive::Encode)]
    struct Inventory {
        recovery_root: Root,
        references: Vec<Reference>,
    }
    let inventory = Inventory {
        recovery_root: bytes(&a["recoveryRoot"]).try_into().unwrap(),
        references: vec![reference],
    };
    assert_eq!(inventory.as_ssz_bytes(), bytes(&a["inventorySSZ"]));
    assert_eq!(raw, bytes(&a["ssz"]));
    let topic = a["topic"].as_str().unwrap().as_bytes();
    let id = tagged(
        b"METIS_GOSSIP_MESSAGE",
        &[
            &bytes(&v["instance"]),
            &u32::try_from(topic.len()).unwrap().to_le_bytes(),
            topic,
            &raw,
        ],
    );
    assert_eq!(id.as_slice(), bytes(&a["messageID"]));
}
