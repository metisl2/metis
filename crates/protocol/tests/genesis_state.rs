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

fn verify_records(manifest: &str, commitments: &str, records: &str) {
    let manifest: Value = serde_json::from_str(manifest).unwrap();
    let commitments: Value = serde_json::from_str(commitments).unwrap();
    let rows: Vec<Value> = serde_json::from_str(records).unwrap();
    let network = bytes(&manifest["Instance"]);
    let expected = bytes(&commitments["ConsensusStateRoot"]);
    let mut namespaces = std::collections::BTreeSet::new();
    for r in rows {
        let ns = u16::try_from(r["Namespace"].as_u64().unwrap()).unwrap();
        assert!(namespaces.insert((ns, bytes(&r["Key"]))));
        let value = bytes(&r["Value"]);
        let widths: &[usize] = match ns {
            1 | 2 => &[32, 32],
            18 => &[32, 8, 8, 8, 8, 8, 8, 8, 8, 8, 8, 1, 1, 20, 20],
            19 => &[8],
            20 => &[8, 8],
            3 => &[32, 20],
            4 => &[32, 20, 20, 1, 8],
            5 => &[8, 8, 1],
            6 => &[8, 8],
            7 => &[8; 4],
            8 | 29 => &[8; 3],
            10 | 13 | 14 | 17 | 27 => &[8],
            11 => &[8, 1, 1, 1],
            12 => &[20, 8],
            15 | 16 => &[8; 5],
            9 => &[],
            22 => &[2, 32],
            28 => &[128],
            _ => panic!("unknown genesis namespace"),
        };
        let value_root = if ns == 9 {
            let (origin, tail) = value.split_at(144);
            let origin = container(origin, &[8, 8, 32, 32, 32, 32]);
            container(&[origin.as_slice(), tail].concat(), &[32, 32, 8, 32, 32, 4])
        } else {
            container(&value, widths)
        };
        assert_eq!(value_root.as_slice(), bytes(&r["ValueRoot"]));
        let key = bytes(&r["Key"]);
        if ns == 22 {
            assert_eq!(key, value[2..]);
        }
        if ns == 27 {
            assert!(key.is_empty());
            assert_eq!(value, 0u64.to_le_bytes());
        }
        if ns == 28 {
            assert!(key.is_empty());
            assert_eq!(value, [0u8; 128]);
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
    for ns in 3..=17 {
        if matches!(ns, 4 | 5 | 11 | 12) {
            for index in 1..=manifest["Sequencers"].as_array().unwrap().len() as u64 {
                assert!(namespaces.remove(&(ns, index.to_le_bytes().to_vec())));
            }
        } else {
            assert!(namespaces.remove(&(ns, vec![])));
        }
    }
    for role in
        std::iter::once(&manifest["Validator"]).chain(manifest["Sequencers"].as_array().unwrap())
    {
        let id = metis_protocol::consensus_key_id(
            network.as_slice().try_into().unwrap(),
            role["Algorithm"].as_u64().unwrap().try_into().unwrap(),
            &bytes(&role["Key"]),
        );
        assert!(namespaces.remove(&(22, id.to_vec())));
    }
    assert!(namespaces.remove(&(27, vec![])));
    assert!(namespaces.remove(&(28, vec![])));
    if let Some(m) = manifest.get("Migration") {
        for claim in m["Claims"].as_array().unwrap() {
            let kind = claim["Kind"].as_u64().unwrap() as u16;
            let mut key = if kind == 2 {
                claim["SequencerIndex"]
                    .as_u64()
                    .unwrap()
                    .to_le_bytes()
                    .to_vec()
            } else {
                vec![]
            };
            key.extend(bytes(&claim["Beneficiary"]));
            assert!(namespaces.remove(&(kind, key)));
        }
        let principals = m["Principals"].as_array().unwrap();
        for seq in 1..=principals.len() as u64 {
            assert!(namespaces.remove(&(18, seq.to_le_bytes().to_vec())));
        }
        // The controlled vector has one immediately payable and one deferred principal.
        for ns in [19, 20] {
            assert!(namespaces.remove(&(ns, 0u64.to_le_bytes().to_vec())));
        }
    }
    assert!(namespaces.is_empty());
}
