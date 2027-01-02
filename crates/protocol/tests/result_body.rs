use alloy_primitives::hex;
use metis_protocol::{
    Hash, HeaderRoot, derive_block_id,
    normal::{Header, ResultBody},
};
use serde_json::Value;
use ssz::{Decode, Encode};
use tree_hash::TreeHash;

#[test]
fn result_body_vectors() {
    let v: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/result-body.json")).unwrap();
    for case in v["valid"].as_array().unwrap() {
        let wire = hex::decode(case["ssz"].as_str().unwrap()).unwrap();
        let body = ResultBody::from_ssz_bytes(&wire).unwrap();
        let start = case["start"].as_u64().unwrap();
        assert_eq!(body.context.execution_time, start);
        assert_eq!(body.da_gas_price, case["price"].as_u64().unwrap());
        assert_eq!(body.context.validator_key_id, [1; 32]);
        assert_eq!(body.context.network_instance_id, [5; 32]);
        assert_eq!(body.as_ssz_bytes(), wire);
        let body_root = body.tree_hash_root().0;
        assert_eq!(hex::encode(body_root), case["root"]);
        let header = Header {
            network_instance_id: [5; 32],
            kind: case["kind"].as_u64().unwrap().try_into().unwrap(),
            height: 9,
            time: start + 2,
            execution_time: start,
            parent_id: [6; 32],
            consensus_root: [7; 32],
            execution_hash: [4; 32],
            body_root,
        };
        let id = derive_block_id(HeaderRoot(Hash(header.tree_hash_root().0)));
        assert_eq!(hex::encode(id.0.0), case["block_id"]);
    }
    for (name, case) in v["invalid"].as_object().unwrap() {
        let raw = hex::decode(case.as_str().unwrap()).unwrap();
        assert!(ResultBody::from_ssz_bytes(&raw).is_err(), "{name}");
    }
}
