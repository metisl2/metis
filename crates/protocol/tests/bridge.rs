use alloy_primitives::{B256, U256, hex};
use metis_protocol::bridge::{SourceDomain, decode_generic};
use serde_json::Value;

#[test]
fn both_message_types_and_domains() -> anyhow::Result<()> {
    use metis_protocol::bridge::decode_asset;
    for (generic, cases) in [
        (
            true,
            include_str!("../../../spec/testvectors/bridge/generic.json"),
        ),
        (
            false,
            include_str!("../../../spec/testvectors/bridge/asset.json"),
        ),
    ] {
        let cases: Vec<Value> = serde_json::from_str(cases)?;
        assert_eq!(cases.len(), 2);
        for v in cases {
            let source: SourceDomain = serde_json::from_value(v["descriptor"].clone())?;
            let raw = hex::decode(v["canonical"].as_str().unwrap())?;
            let decode = |d: &SourceDomain, n, bytes: &[u8]| {
                if generic {
                    decode_generic(d, n, bytes).map(|v| v.2)
                } else {
                    decode_asset(d, n, bytes).map(|v| v.2)
                }
            };
            let ids = decode(&source, 7, &raw)?;
            if generic {
                assert_eq!(decode_generic(&source, 7, &raw)?.1.targetGas, 65537);
                assert!(decode_asset(&source, 7, &raw).is_err());
            } else {
                assert_eq!(
                    decode_asset(&source, 7, &raw)?.1.amount,
                    (U256::from(1) << 96) + U256::from(1)
                );
                assert!(decode_generic(&source, 7, &raw).is_err());
            }
            for (field, id) in [
                ("sourceDomain", source.hash()?),
                ("messageID", ids.message_id),
                ("sourceKey", ids.source_key),
                ("leaf", ids.leaf),
            ] {
                assert_eq!(id, serde_json::from_value::<B256>(v[field].clone())?);
            }
            let next = decode(&source, 8, &raw)?;
            assert_ne!(ids.message_id, next.message_id);
            assert_eq!(ids.source_key, next.source_key);
            let mut other = source.clone();
            other.outboxInstanceId[0] ^= 1;
            assert_ne!(ids.message_id, decode(&other, 7, &raw)?.message_id);
            for version in [0, 2] {
                other.bridgeVersion = version;
                assert!(decode(&other, 7, &raw).is_err());
            }
            assert!(decode(&source, 7, &[raw.as_slice(), &[0]].concat()).is_err());
            let wire: Value =
                serde_json::from_str(include_str!("../../../spec/testvectors/bridge/wire.json"))?;
            for invalid in wire["bad"].as_array().unwrap() {
                assert!(
                    decode(&source, 7, &hex::decode(invalid["raw"].as_str().unwrap())?).is_err(),
                    "{}",
                    invalid["reason"]
                );
            }
        }
    }
    Ok(())
}

#[test]
fn historical_range() -> anyhow::Result<()> {
    use metis_protocol::bridge::verify_range;
    let v: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/bridge/ranges.json"))?;
    let leaf: B256 = serde_json::from_value(v["leaf"].clone())?;
    for c in v["cases"].as_array().unwrap() {
        let root = serde_json::from_value(c["root"].clone())?;
        let n = c["n"].as_u64().unwrap();
        let a = c["start"].as_u64().unwrap();
        let leaves = vec![leaf; c["width"].as_u64().unwrap() as usize];
        let mut aux: Vec<B256> = serde_json::from_value(c["aux"].clone())?;
        verify_range(root, n, a, leaves.clone(), &aux)?;
        if !aux.is_empty() {
            assert!(verify_range(root, n, a, leaves.clone(), &aux[1..]).is_err());
        }
        aux.push(B256::ZERO);
        assert!(verify_range(root, n, a, leaves, &aux).is_err());
    }
    let epochs: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/imt/epoch.json"))?;
    let root = serde_json::from_value(
        epochs
            .as_array()
            .unwrap()
            .iter()
            .find(|v| v["count"] == 5)
            .unwrap()["root"]
            .clone(),
    )?;
    let word = |n: u64| B256::from(U256::from(n).to_be_bytes::<32>());
    verify_range(root, 5, 1, (2..=4).map(word).collect(), &[word(1), word(5)])?;
    assert!(verify_range(root, 5, 1, (2..=4).map(word).collect(), &[word(5), word(1)]).is_err());
    Ok(())
}

#[test]
fn static_root_references() -> anyhow::Result<()> {
    use metis_protocol::bridge::{RootIdentity, root_ref_id};
    let vectors: Vec<Value> =
        serde_json::from_str(include_str!("../../../spec/testvectors/bridge/asset.json"))?;
    let source: SourceDomain = serde_json::from_value(vectors[1]["descriptor"].clone())?;
    let wire: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/bridge/wire.json"))?;
    let v = &wire["static"];
    let tree: B256 = serde_json::from_value(v["treeID"].clone())?;
    assert_eq!(source.tree_id(7)?, tree);
    assert_ne!(source.tree_id(8)?, tree);
    let mut raw = hex::decode(v["ref"].as_str().unwrap())?;
    let mut r = RootIdentity {
        sourceDomain: source.hash()?,
        outboxInstanceId: source.outboxInstanceId,
        bridgeVersion: 1,
        epochCapacity: 7,
        epoch: 1,
        epochStartNonce: 7,
        epochCount: 2,
        rootGlobalCount: 9,
        root: B256::from_slice(&raw[96..128]),
    };
    let root = r.verify_source(&source, 7)?;
    assert!(r.verify_source(&source, 8).is_err());
    let mut other = source.clone();
    other.outboxInstanceId[0] ^= 1;
    assert!(r.verify_source(&other, 7).is_err());
    for v in [0, 2] {
        r.bridgeVersion = v;
        assert!(r.id().is_err());
    }
    r.bridgeVersion = 1;
    r.epochCapacity = 1;
    assert!(r.id().is_err());
    let evidence = serde_json::from_value(v["evidenceID"].clone())?;
    assert_eq!(
        root_ref_id(&raw, root, evidence)?,
        serde_json::from_value::<B256>(v["rootRefID"].clone())?
    );
    assert!(root_ref_id(&raw, root, B256::ZERO).is_err());
    for i in [128, 159, 191] {
        raw[i] ^= 1;
        assert!(root_ref_id(&raw, root, evidence).is_err());
        raw[i] ^= 1;
    }
    Ok(())
}

#[test]
fn absent_and_present_empty_checkpoint() -> anyhow::Result<()> {
    use metis_protocol::bridge::{Checkpoint, checkpoint};
    let domain = B256::repeat_byte(1);
    let mut data = [0u8; 96];
    assert_eq!(checkpoint(domain, &data)?, None);
    data[..32].copy_from_slice(domain.as_slice());
    assert_eq!(
        checkpoint(domain, &data)?,
        Some(Checkpoint {
            identity: domain,
            root: B256::ZERO,
            count: 0
        })
    );
    data[63] = 1;
    assert!(checkpoint(domain, &data).is_err());
    data[95] = 1;
    assert_eq!(checkpoint(domain, &data)?.unwrap().count, 1);
    Ok(())
}
