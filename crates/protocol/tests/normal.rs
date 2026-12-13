#[path = "../../test-support/archive.rs"]
mod archive;
use archive::Fixture;
#[path = "support/signature.rs"]
mod signing;

use alloy_primitives::hex;
use metis_protocol::{
    Hash,
    normal::{Input, ReplayRecord, ResultBody},
    payload::{ObjectDescriptor, payload_commitment},
};
use ssz::{Decode, Encode};
use tree_hash::TreeHash;

#[test]
fn signed_normal_vector() {
    let bytes = include_bytes!("../../../spec/testvectors/normal.ssz");
    let record = ReplayRecord::from_ssz_bytes(bytes).unwrap();
    assert_eq!(record.as_ssz_bytes(), bytes);
    let commitments: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/genesis/commitments.json")).unwrap();
    let parent = &record.open.parent;
    assert_eq!((parent.h, parent.e, record.open.height), (0, 0, 1));
    for (actual, field) in [
        (parent.block_id, "GenesisBlockID"),
        (parent.consensus_root, "ConsensusStateRoot"),
        (parent.execution_hash, "ExecutionBlockHash"),
        (parent.execution_root, "ExecutionStateRoot"),
    ] {
        assert_eq!(
            format!("0x{}", hex::encode(actual)),
            commitments[field],
            "{field}"
        );
    }
    assert_eq!(record.header.parent_id, parent.block_id);

    assert_eq!(
        (record.header.kind, record.header.height, parent.e + 1),
        (1, 1, 1)
    );
    let manifest: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/genesis/manifest.json")).unwrap();
    let key = |role: &serde_json::Value| {
        hex::decode(role["Key"].as_str().unwrap().strip_prefix("0x").unwrap()).unwrap()
    };
    let validator = key(&manifest["Validator"]);
    assert_eq!(record.winner.bid.sequencer_index, 1);
    for (tag, root, sig, signer) in [
        (
            b"METIS_BLOCK_SIGN".as_slice(),
            record.header.tree_hash_root(),
            &record.signature,
            &validator,
        ),
        (
            b"METIS_BID_SIGN",
            record.winner.bid.tree_hash_root(),
            &record.winner.signature,
            &key(&manifest["Sequencers"][0]),
        ),
    ] {
        signing::signature(tag, root.0, sig, signer);
    }
    let input = Input::from_ssz_bytes(&record.original_input).unwrap();
    assert_eq!(input.as_ssz_bytes().as_slice(), &record.original_input[..]);
    assert_eq!(input.transactions.len(), 4);
    assert_eq!(input.bid_gwei, record.winner.bid.amount);
    assert_eq!(
        record.body.decision_window_start,
        record.selection.signed_time
    );
    assert_eq!(
        record.winner.descriptor,
        ObjectDescriptor::new(1, 1, &record.original_input)
    );
    assert_eq!(
        payload_commitment(
            Hash(record.winner.bid.auction_id),
            record.winner.descriptor,
            &[]
        )
        .0,
        record.body.payload
    );
    assert_eq!(record.winner.bid.payload, record.body.payload);
    assert_eq!(record.body.execution_hash, record.header.execution_hash);
    let mut context = b"METIS_HEIGHT_CONTEXT".to_vec();
    context.resize(32, 0);
    record.open.parent.ssz_append(&mut context);
    context.extend_from_slice(&record.open.protocol_profile);
    context.extend_from_slice(&record.open.execution_profile);
    assert_eq!(
        record.open.height_context,
        metis_protocol::keccak256(&context).0
    );
    assert_eq!(record.body.open_root, record.open.tree_hash_root().0);
    let winner = record.winner.bid.id();
    assert_eq!(record.selection.winning_bid, winner);
    assert_eq!(record.body.selection_root, record.selection.id());
    assert_eq!(record.body.tree_hash_root().0, record.header.body_root);
    fn priced_body(wire: Vec<u8>, offset: usize) -> Vec<u8> {
        let mut legacy = wire[..128].to_vec();
        legacy.extend_from_slice(&224u64.to_le_bytes());
        legacy.extend_from_slice(&wire[128..]);
        let old_offset = offset + 8;
        legacy[old_offset..old_offset + 4]
            .copy_from_slice(&((old_offset + 4) as u32).to_le_bytes());
        legacy
    }
    let legacy = priced_body(record.body.as_ssz_bytes(), 137);
    assert!(ResultBody::from_ssz_bytes(&legacy).is_err());
    assert_eq!(
        record.header.execution_hash,
        record.winner.bid.execution_hash
    );
    // The second signed Result and its Open reference the first BlockID.
    let mut domain = [0; 32];
    domain[..14].copy_from_slice(b"METIS_BLOCK_ID");
    let id = metis_protocol::derive_block_id(
        metis_protocol::HeaderRoot(Hash(record.header.tree_hash_root().0)),
        metis_protocol::BlockIDDomain(Hash(domain)),
    );
    let archive = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/normal-history.tar.gz");
    let history = Fixture::open(archive, None).unwrap();
    assert_eq!(history.read("1.ssz").unwrap().as_slice(), bytes.as_slice());
    let second = ReplayRecord::from_ssz_bytes(&history.read("2.ssz").unwrap()).unwrap();
    signing::signature(
        b"METIS_BLOCK_SIGN",
        second.header.tree_hash_root().0,
        &second.signature,
        &validator,
    );
    assert_eq!(second.open.height, 2);
    assert_eq!(id.0.0, second.header.parent_id);
    assert_eq!(id.0.0, second.open.parent.block_id);
}
#[test]
fn witness_sections_require_a_complete_four_item_list() {
    use metis_protocol::normal::WitnessSections;

    let encoded = [0xc4, 0x01, 0x80, 0xc0, 0x04];
    let sections = WitnessSections::decode(&encoded).unwrap();
    assert_eq!(sections.head, &encoded[1..2]);
    assert_eq!(sections.native_table, &encoded[2..3]);
    assert_eq!(sections.native_frontier, &encoded[3..4]);
    assert_eq!(sections.execution, &encoded[4..5]);

    for malformed in [&encoded[..4], &[0xc4, 0x01, 0x80, 0xc0, 0x81], &[0x80]] {
        assert!(
            WitnessSections::decode(malformed).is_err(),
            "{malformed:02x?}"
        );
    }
    for (encoded, reason) in [
        (
            &[0xc3, 0x01, 0x80, 0xc0][..],
            "expected four Witness sections",
        ),
        (
            &[0xc5, 0x01, 0x80, 0xc0, 0x04, 0x05],
            "expected four Witness sections",
        ),
        (
            &[0xc4, 0x01, 0x80, 0xc0, 0x04, 0x05],
            "trailing Witness data",
        ),
    ] {
        assert_eq!(
            WitnessSections::decode(encoded).unwrap_err().to_string(),
            reason
        );
    }
}

#[test]
fn candidate_layout() {
    for (suffix, count, reveals) in [
        ("", 0, 0),
        ("0400000001", 1, 0),
        ("0800000009000000010203", 2, 0),
        ("", 0, 1),
    ] {
        let mut raw = hex::decode("01000000000000001000000010000000").unwrap();
        raw.extend(hex::decode(suffix).unwrap());
        raw[12] = raw.len() as u8;
        if reveals == 1 {
            raw.extend(7u64.to_le_bytes());
            raw.extend(1u16.to_le_bytes());
            raw.extend([0; 64]);
        }
        let input = Input::from_ssz_bytes(&raw).unwrap();
        assert_eq!(input.bid_gwei, 1);
        assert_eq!(input.transactions.len(), count);
        assert_eq!(input.key_reveals.len(), reveals);
        assert_eq!(input.as_ssz_bytes(), raw);
    }
    for bad in [
        "010000000000000010000000100000",
        "0100000000000000110000001100000000",
        "0100000000000000100000000f000000",
    ] {
        assert!(Input::from_ssz_bytes(&hex::decode(bad).unwrap()).is_err());
    }
}

#[test]
fn candidate_transaction_limit() {
    for n in [65536u32, 65537] {
        let mut raw = hex::decode("010000000000000010000000").unwrap();
        raw.extend((16 + 5 * n).to_le_bytes());
        for i in 0..n {
            raw.extend((4 * n + i).to_le_bytes());
        }
        raw.resize(raw.len() + n as usize, 0);
        assert_eq!(Input::from_ssz_bytes(&raw).is_ok(), n == 65536);
    }
}
