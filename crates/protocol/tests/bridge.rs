use alloy_primitives::{B256, U256, hex};
use alloy_sol_types::SolValue;
use metis_protocol::bridge::{SourceDomain, decode_generic};
use serde_json::Value;

#[test]
fn generic_messages() {
    let cases: Vec<Value> = serde_json::from_str(include_str!(
        "../../../spec/testvectors/bridge/generic.json"
    ))
    .unwrap();
    assert_eq!(cases.len(), 2);
    for (direction, v) in cases.iter().enumerate() {
        let word = |n: u64| B256::from(U256::from(n).to_be_bytes::<32>());
        let source = SourceDomain {
            sourceChainId: U256::from(1),
            sourceNetworkInstanceId: word(2),
            targetChainId: U256::from(3),
            targetNetworkInstanceId: word(4),
            outboxInstanceId: word(5),
            bridgeVersion: 1,
            direction: direction as u8,
        };
        let mut raw =
            hex::decode(v["canonical"].as_str().unwrap().trim_start_matches("0x")).unwrap();
        let (e, action, ids) = decode_generic(&source, &raw).unwrap();
        assert_eq!(action.targetGasLimit, 65537);
        assert_eq!(e.sourceNonce, 7);
        for (name, id) in [
            ("messageID", ids.message_id),
            ("leaf", ids.leaf),
            ("sourceKey", ids.source_key),
        ] {
            assert_eq!(id, v[name].as_str().unwrap().parse::<B256>().unwrap());
        }
        let mut wrong = e;
        wrong.sourceFee.serviceGasUnits += 1;
        assert!(decode_generic(&source, &wrong.abi_encode()).is_err());
        let mut other = source.clone();
        other.outboxInstanceId = word(6);
        assert!(decode_generic(&other, &raw).is_err());
        for unknown in [0, 2] {
            other.bridgeVersion = unknown;
            assert!(other.hash().is_err());
        }
        raw.push(0);
        assert!(decode_generic(&source, &raw).is_err());
    }
}

#[test]
fn asset_messages() {
    use metis_protocol::bridge::decode_asset;
    let cases: Vec<Value> =
        serde_json::from_str(include_str!("../../../spec/testvectors/bridge/asset.json")).unwrap();
    assert_eq!(cases.len(), 2);
    for (direction, v) in cases.iter().enumerate() {
        let word = |n: u64| B256::from(U256::from(n).to_be_bytes::<32>());
        let source = SourceDomain {
            sourceChainId: U256::from(1),
            sourceNetworkInstanceId: word(2),
            targetChainId: U256::from(3),
            targetNetworkInstanceId: word(4),
            outboxInstanceId: word(5),
            bridgeVersion: 1,
            direction: direction as u8,
        };
        let raw = hex::decode(v["canonical"].as_str().unwrap().trim_start_matches("0x")).unwrap();
        let (mut e, mut asset, ids) = decode_asset(&source, &raw).unwrap();
        assert_eq!(asset.amount, (U256::from(1) << 96) + U256::from(1));
        for (field, id) in [
            ("messageID", ids.message_id),
            ("leaf", ids.leaf),
            ("sourceKey", ids.source_key),
        ] {
            assert_eq!(id, v[field].as_str().unwrap().parse::<B256>().unwrap());
        }
        assert!(decode_generic(&source, &raw).is_err());
        assert_eq!(
            e.sourceFee.serviceGasUnits.to_string(),
            v["serviceGasUnits"].as_str().unwrap()
        );
        assert!(decode_asset(&source, &[raw.as_slice(), &[0]].concat()).is_err());
        let mut other = e.clone();
        other.sourceFee.serviceGasUnits += 1;
        let changed = decode_asset(&source, &other.abi_encode());
        if direction == 0 {
            let (_, _, different) = changed.unwrap();
            assert_ne!(ids.message_id, different.message_id);
            assert_ne!(ids.leaf, different.leaf);
            assert_eq!(ids.source_key, different.source_key);
        } else {
            assert!(changed.is_err());
        }
        other = e.clone();
        other.sourceFee.canonicalMessageBytes += 1;
        assert!(decode_asset(&source, &other.abi_encode()).is_err());
        asset.direction = 1 - source.direction;
        e.payload = asset.abi_encode().into();
        assert!(decode_asset(&source, &e.abi_encode()).is_err());
    }
}

#[test]
fn historical_range() {
    use alloy_primitives::keccak256;
    use metis_protocol::bridge::verify_range;
    let word = |n: u64| B256::from(U256::from(n).to_be_bytes::<32>());
    let pair = |l: B256, r: B256| keccak256([l.0, r.0].concat());
    let mut row: Vec<_> = (1..=5).map(word).collect();
    let mut empty = B256::ZERO;
    let mut aux = vec![];
    for level in 0..32 {
        if level == 0 {
            aux.push(row[0]);
        }
        if level == 2 {
            aux.push(row[1]);
        }
        if level > 2 {
            aux.push(empty);
        }
        if row.len() % 2 == 1 {
            row.push(empty);
        }
        row = row
            .as_chunks::<2>()
            .0
            .iter()
            .map(|v| pair(v[0], v[1]))
            .collect();
        empty = pair(empty, empty);
    }
    assert_eq!(
        keccak256(aux.iter().flat_map(|h| h.0).collect::<Vec<_>>()).to_string(),
        "0x8fd3daf3e5b187a5d6324a28260fdb628dfdcf8559f8a82c0f5e52a491838129"
    );
    let leaves: Vec<_> = (2..=4).map(word).collect();
    verify_range(row[0], 5, 1, leaves.clone(), &aux).unwrap();
    aux.swap(0, 1);
    assert!(verify_range(row[0], 5, 1, leaves, &aux).is_err());
}

#[test]
fn root_identity() {
    let v: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/bridge/root.json")).unwrap();
    let mut r: metis_protocol::bridge::RootIdentity =
        serde_json::from_value(v["identity"].clone()).unwrap();
    assert_eq!(
        r.id().unwrap(),
        v["id"].as_str().unwrap().parse::<B256>().unwrap()
    );
    for version in [0, 2] {
        r.bridgeVersion = version;
        assert!(r.id().is_err());
    }
    r.bridgeVersion = 1;
    r.epochCapacity = r.epochCount - 1;
    assert!(r.id().is_err());
}

#[test]
fn static_root_references() -> anyhow::Result<()> {
    use metis_protocol::bridge::{RootIdentity, root_ref_id};
    // The Generic route in tools/bridge/deploy.sh fixes the capacity independently of the proof.
    const CAPACITY: u64 = 3;
    let discovery: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/executor/static-discovery.json"
    ))?;
    let tiles: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/imt/tiles.json"))?;
    let source: SourceDomain = serde_json::from_value(discovery["source"].clone())?;
    let tree: B256 = serde_json::from_value(tiles["tree"].clone())?;
    assert_eq!(source.tree_id(CAPACITY)?, tree);
    assert_ne!(source.tree_id(CAPACITY + 1)?, tree);
    let root: B256 = serde_json::from_value(tiles["rootIdentity"].clone())?;
    let path = format!("v1/roots/{root}/root.bin");
    let raw = hex::decode(discovery["objects"][path].as_str().unwrap())?;
    let identity = RootIdentity::abi_decode_validate(&raw)?;
    assert_eq!(identity.verify_source(&source, CAPACITY)?, root);
    assert!(identity.verify_source(&source, CAPACITY + 1).is_err());
    let mut other = source.clone();
    other.outboxInstanceId[0] ^= 1;
    assert!(identity.verify_source(&other, CAPACITY).is_err());
    let evidence: B256 = serde_json::from_value(tiles["evidence"].clone())?;
    for case in ["valid", "badPadding", "unsupported"] {
        let raw = hex::decode(tiles[case]["raw"].as_str().unwrap())?;
        let id: B256 = serde_json::from_value(tiles[case]["id"].clone())?;
        if case == "valid" {
            assert_eq!(root_ref_id(&raw, root, evidence)?, id);
            assert!(root_ref_id(&raw, root, B256::ZERO).is_err());
        } else {
            assert!(root_ref_id(&raw, root, evidence).is_err());
        }
    }
    Ok(())
}
