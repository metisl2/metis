#[path = "support/hash.rs"]
mod hash;
use alloy_primitives::hex;
use hash::tagged;

use serde_json::Value;
use sha2::{Digest, Sha256};
type Root = [u8; 32];

fn bytes(value: &Value) -> Vec<u8> {
    hex::decode(value.as_str().unwrap().strip_prefix("0x").unwrap()).unwrap()
}

fn merkle(mut fields: Vec<Root>) -> Root {
    fields.resize(fields.len().next_power_of_two(), [0; 32]);
    while fields.len() > 1 {
        fields = fields
            .as_chunks::<2>()
            .0
            .iter()
            .map(|pair| Sha256::digest(pair.concat()).into())
            .collect();
    }
    fields[0]
}

fn container(input: &[u8], widths: &[usize]) -> Root {
    let mut input = input;
    let mut fields = Vec::new();
    for width in widths {
        let (field, rest) = input.split_at(*width);
        input = rest;
        let chunks = field
            .chunks(32)
            .map(|bytes| {
                let mut chunk = [0; 32];
                chunk[..bytes.len()].copy_from_slice(bytes);
                chunk
            })
            .collect();
        fields.push(merkle(chunks));
    }
    assert!(input.is_empty());
    merkle(fields)
}

#[test]
fn verify_genesis_records() {
    verify_records(
        include_str!("../../../spec/genesis/manifest.json"),
        include_str!("../../../spec/genesis/commitments.json"),
        include_str!("../../../spec/testvectors/genesis_state.json"),
    );
}

#[test]
fn verify_migration_genesis_records() {
    verify_records(
        include_str!("../../../spec/testvectors/migration/network/manifest.json"),
        include_str!("../../../spec/testvectors/migration/network/commitments.json"),
        include_str!("../../../spec/testvectors/migration/network/records.json"),
    );
}

#[test]
fn verify_all_exiting_genesis() {
    verify_records(
        include_str!("../../../spec/testvectors/migration/all-exiting/manifest.json"),
        include_str!("../../../spec/testvectors/migration/all-exiting/commitments.json"),
        include_str!("../../../spec/testvectors/migration/all-exiting/records.json"),
    );
}

#[test]
fn verify_empty_genesis() {
    let cold: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/production/cold.json"
    ))
    .unwrap();
    assert_eq!(cold["Manifest"]["Sequencers"], serde_json::json!([]));
    verify_records(
        &cold["Manifest"].to_string(),
        &cold["Genesis"].to_string(),
        &cold["Records"].to_string(),
    );
}

fn verify_records(manifest: &str, commitments: &str, records: &str) {
    let manifest: Value = serde_json::from_str(manifest).unwrap();
    let commitments: Value = serde_json::from_str(commitments).unwrap();
    let rows: Vec<Value> = serde_json::from_str(records).unwrap();
    let network = bytes(&manifest["Instance"]);
    let expected = bytes(&commitments["ConsensusStateRoot"]);
    let mut namespaces = std::collections::BTreeSet::new();
    let members = manifest["Sequencers"].as_array().unwrap();
    let count = members.len() as u64;
    let exit = &manifest["Migration"]["HistoricalExitRefs"];
    let reg: Vec<_> = (0..count)
        .filter(|i| exit.get(i.to_string()).is_none())
        .collect();
    assert!(reg.len() <= 64);
    if manifest.get("Migration").is_none() {
        assert_eq!(reg.len(), members.len());
    }
    let minimum = manifest["MinBondGwei"].as_u64().unwrap();
    let max_bid = manifest["MaxBidGwei"].as_u64().unwrap();
    let max_bond = manifest["MaxBondGwei"].as_u64().unwrap();
    let boost = manifest["MaxBondBoostBPS"].as_u64().unwrap();
    assert!(
        minimum > 0
            && minimum < max_bond
            && max_bid > 0
            && boost <= 2000
            && manifest["Economics"]["SlashBPS"].as_u64().unwrap() <= 10_000
    );
    let principal = manifest["Migration"]["Principals"].as_array();
    // Independent expectations for the two controlled E41 packages.
    // Initial FIFO entries follow import order, unlike the deferred heap.
    let (rights, fifo, heap): (&[(u64, u64)], &[u64], &[u64]) = if reg.is_empty() {
        (
            &[(0, 9), (0, 4), (0, 6), (0, 1), (0, 2), (1, 4)],
            &[1, 4],
            &[3, 5, 2, 6],
        )
    } else {
        (&[(0, 9), (1, 4)], &[1], &[2])
    };
    let pending: Vec<_> = (0..count)
        .map(|i| {
            principal
                .into_iter()
                .flatten()
                .filter(|p| p["Entity"].as_u64().unwrap() == i)
                .map(|p| p["AmountGwei"].as_u64().unwrap())
                .sum::<u64>()
        })
        .collect();
    let words = |values: &[u64]| {
        values
            .iter()
            .flat_map(|v| v.to_le_bytes())
            .collect::<Vec<u8>>()
    };
    let key_id = |role: &Value| {
        metis_protocol::consensus_key_id(
            network.as_slice().try_into().unwrap(),
            role["Algorithm"].as_u64().unwrap().try_into().unwrap(),
            &bytes(&role["Key"]),
        )
    };
    for r in rows {
        let ns = u16::try_from(r["Namespace"].as_u64().unwrap()).unwrap();
        assert!(namespaces.insert((ns, bytes(&r["Key"]))));
        let value = bytes(&r["Value"]);
        let widths: &[usize] = match ns {
            31 => &[8],
            32 => &[],
            18 => &[32, 8, 8, 8, 8, 8, 8, 8, 8, 8, 8, 1, 1, 20, 20, 1],
            19 => &[8],
            20 => &[8, 8],
            3 => &[32, 20],
            4 => &[32, 20, 20, 1, 8],
            5 => &[8; 3],
            6 => &[8; 4],
            7 => &[8; 5],
            8 | 29 => &[8; 3],
            10 | 13 | 14 | 17 | 27 => &[8],
            11 => &[8, 1, 1, 1],
            12 => &[20, 8],
            15 | 16 => &[8; 5],
            9 => &[],
            22 => &[2, 32],
            28 => &[512],
            _ => panic!("unknown genesis namespace"),
        };
        let value_root = if ns == 32 {
            assert_eq!(value, words(&reg));
            let mut packed = value.clone();
            packed.resize(512, 0);
            let data = merkle(packed.as_chunks::<32>().0.to_vec());
            merkle(vec![data, container(&words(&[reg.len() as u64]), &[8])])
        } else if ns == 9 {
            let (origin, tail) = value.split_at(144);
            let origin = container(origin, &[8, 8, 32, 32, 32, 32]);
            container(&[origin.as_slice(), tail].concat(), &[32, 32, 8, 32, 32, 4])
        } else {
            container(&value, widths)
        };
        assert_eq!(value_root.as_slice(), bytes(&r["ValueRoot"]));
        let key = bytes(&r["Key"]);
        match ns {
            3 => {
                let validator = &manifest["Validator"];
                assert_eq!(
                    value,
                    [key_id(validator).to_vec(), bytes(&validator["Beneficiary"])].concat()
                );
            }
            4 => {
                let i = u64::from_le_bytes(key.as_slice().try_into().unwrap());
                let member = &members[i as usize];
                assert_eq!(
                    value,
                    [
                        key_id(member).to_vec(),
                        bytes(&member["Owner"]),
                        bytes(&member["Beneficiary"]),
                        vec![1],
                        words(&[0])
                    ]
                    .concat()
                );
            }
            12 => assert_eq!(value, [0; 28]),
            5 | 11 => {
                let i = u64::from_le_bytes(key.as_slice().try_into().unwrap());
                let member = &members[i as usize];
                let active = member["BondGwei"].as_u64().unwrap();
                let bid = member["BidBalanceGwei"].as_u64().unwrap();
                let exiting = !reg.contains(&i);
                if manifest.get("Migration").is_none() {
                    assert!(active >= minimum);
                }
                if ns == 5 {
                    assert_eq!(value, words(&[active, pending[i as usize], bid]));
                } else {
                    assert_eq!(&value[..9], &[0; 9]);
                    assert_eq!(value[9] != 0, exiting);
                    assert_eq!(
                        value[10] != 0,
                        exiting && (active | bid | pending[i as usize]) == 0
                    );
                }
            }
            6 => assert_eq!(value, words(&[minimum, max_bid, max_bond, boost])),
            7 => {
                let sum = |k: &str| members.iter().map(|m| m[k].as_u64().unwrap()).sum::<u64>();
                let custody = [
                    sum("BondGwei"),
                    manifest["RewardPoolGwei"].as_u64().unwrap(),
                    0,
                    pending.iter().sum(),
                    sum("BidBalanceGwei"),
                ];
                assert_eq!(value, words(&custody));
                if manifest.get("Migration").is_some() {
                    let (funding, liquid) = if reg.is_empty() {
                        (22_057, 999_998_943)
                    } else {
                        (22_044, 999_998_956)
                    };
                    assert_eq!(custody.iter().sum::<u64>(), funding);
                    assert_eq!(manifest["LiquidGwei"], liquid);
                }
            }
            10 => assert_eq!(value, count.checked_sub(1).unwrap().to_le_bytes()),
            18 => {
                let seq = u64::from_le_bytes(key.as_slice().try_into().unwrap());
                let p = &principal.unwrap()[(seq - 1) as usize];
                let entity = p["Entity"].as_u64().unwrap();
                let amount = p["AmountGwei"].as_u64().unwrap();
                let mature = p["MatureAt"].as_u64().unwrap();
                let position = fifo.iter().position(|&s| s == seq);
                assert_eq!(
                    position.is_some(),
                    mature
                        <= manifest["Migration"]["SourceFinalTimestamp"]
                            .as_u64()
                            .unwrap()
                );
                let queued = if position.is_some() { 41 } else { 0 };
                let index = position.unwrap_or_default() as u64;
                assert_eq!((entity, amount), rights[(seq - 1) as usize]);
                assert_eq!(
                    value,
                    [
                        bytes(&p["ID"]),
                        words(&[seq, entity, amount, mature, queued, 0, 0, index, 0, 0]),
                        vec![2, 3],
                        bytes(&p["Applicant"]),
                        bytes(&p["Recipient"]),
                        vec![0], // Imported principal has no rejection reason.
                    ]
                    .concat()
                );
            }
            19 | 20 => {
                let index = u64::from_le_bytes(key.as_slice().try_into().unwrap()) as usize;
                if ns == 19 {
                    assert_eq!(value, words(&[fifo[index]]));
                } else {
                    let seq = heap[index];
                    let p = &principal.unwrap()[(seq - 1) as usize];
                    assert_eq!(value, words(&[p["MatureAt"].as_u64().unwrap(), seq]));
                }
            }
            31 => {
                let i = u64::from_le_bytes(value.as_slice().try_into().unwrap());
                assert_eq!(key, key_id(&members[i as usize]));
            }
            _ => {}
        }
        if ns == 22 {
            assert_eq!(key, value[2..]);
        }
        if ns == 27 {
            assert!(key.is_empty());
            assert_eq!(value, 0u64.to_le_bytes());
        }
        if ns == 28 {
            assert!(key.is_empty());
            assert_eq!(value, [0u8; 512]);
        }
        if ns == 15 {
            assert_eq!(
                value[32..],
                manifest["Economics"]["KeyRevealTimeout"]
                    .as_u64()
                    .unwrap()
                    .to_le_bytes()
            );
        }
        let path = tagged(b"METIS_STATE_KEY", &[&network, &ns.to_le_bytes(), &key]);
        assert_eq!(path.as_slice(), bytes(&r["Path"]));
        let mut cur = tagged(
            b"METIS_STATE_LEAF",
            &[&path, &ns.to_le_bytes(), &1u16.to_le_bytes(), &value_root],
        );
        let proof = bytes(&r["Proof"]);
        let (bits, mut rest) = proof.split_at(32);
        let mut empty = tagged(b"METIS_STATE_EMPTY", &[&network]);
        for h in 0..256 {
            let sibling = if bits[h / 8] & (1 << (h % 8)) != 0 {
                let (s, r) = rest.split_at(32);
                rest = r;
                assert_ne!(s, empty);
                s
            } else {
                &empty
            };
            cur = if path[31 - h / 8] & (1 << (h % 8)) == 0 {
                tagged(b"METIS_STATE_NODE", &[&cur, sibling])
            } else {
                tagged(b"METIS_STATE_NODE", &[sibling, &cur])
            };
            empty = tagged(b"METIS_STATE_NODE", &[&empty, &empty]);
        }
        assert!(rest.is_empty());
        assert_eq!(cur.as_slice(), expected);
    }
    assert!(namespaces.remove(&(29, vec![])));
    assert!(namespaces.remove(&(32, vec![])));
    for ns in 3..=17 {
        if ns == 10 && members.is_empty() {
            assert!(!namespaces.contains(&(10, vec![])));
            continue;
        }
        if matches!(ns, 4 | 5 | 11 | 12) {
            for index in 0..manifest["Sequencers"].as_array().unwrap().len() as u64 {
                assert!(namespaces.remove(&(ns, index.to_le_bytes().to_vec())));
            }
        } else {
            assert!(namespaces.remove(&(ns, vec![])));
        }
    }
    for role in
        std::iter::once(&manifest["Validator"]).chain(manifest["Sequencers"].as_array().unwrap())
    {
        let id = key_id(role);
        assert!(namespaces.remove(&(22, id.to_vec())));
        if role != &manifest["Validator"] {
            assert!(namespaces.remove(&(31, id.to_vec())));
        }
    }
    assert!(namespaces.remove(&(27, vec![])));
    assert!(namespaces.remove(&(28, vec![])));
    if let Some(m) = manifest.get("Migration") {
        let principals = m["Principals"].as_array().unwrap();
        for seq in 1..=principals.len() as u64 {
            assert!(namespaces.remove(&(18, seq.to_le_bytes().to_vec())));
        }
        assert_eq!(principals.len(), rights.len());
        for (ns, items) in [(19, fifo), (20, heap)] {
            for index in 0..items.len() as u64 {
                assert!(namespaces.remove(&(ns, index.to_le_bytes().to_vec())));
            }
        }
    }
    assert!(namespaces.is_empty());
}
