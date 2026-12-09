#[path = "support/invalid_ssz.rs"]
mod invalid_ssz;

use alloy_primitives::hex;
use metis_protocol::{DecisionRecovery, SignedRecoveryNotice};
use serde::Deserialize;
use ssz::{Decode, Encode};
use std::collections::BTreeMap;
use tree_hash::TreeHash;

#[derive(Deserialize)]
struct Case {
    name: String,
    round: u64,
    notice: String,
    ssz: String,
    root: Option<String>,
}
impl Case {
    fn notice(&self) -> Option<SignedRecoveryNotice> {
        if self.notice.is_empty() {
            None
        } else {
            Some(SignedRecoveryNotice::from_ssz_bytes(&hex::decode(&self.notice).unwrap()).unwrap())
        }
    }
}

#[derive(Deserialize)]
struct Vectors {
    valid: Vec<Case>,
    invalid_pairs: Vec<Case>,
    invalid_wire: BTreeMap<String, invalid_ssz::InvalidWire>,
    key_reveal_fault: FaultCase,
}

#[derive(Deserialize)]
struct FaultCase {
    index: u8,
    stage: u8,
    ssz: String,
    root: String,
}

#[test]
fn decision_recovery_vectors() {
    let vectors: Vectors = serde_json::from_str(include_str!(
        "../../../spec/testvectors/decision_recovery.json"
    ))
    .unwrap();
    for case in vectors.valid {
        let value = DecisionRecovery::new(case.round, case.notice()).unwrap();
        let wire = hex::decode(&case.ssz).unwrap();
        assert_eq!(value.as_ssz_bytes(), wire, "{}", case.name);
        assert_eq!(
            DecisionRecovery::from_ssz_bytes(&wire).unwrap(),
            value,
            "{}",
            case.name
        );
        assert_eq!(
            hex::encode(value.tree_hash_root()),
            case.root.unwrap(),
            "{}",
            case.name
        );
    }
    for case in vectors.invalid_pairs {
        let reason = match case.name.as_str() {
            "missing" => "missing recovery notice for positive round",
            "unexpected" => "round zero carries a recovery notice",
            "wrong_round" => "recovery notice round differs from decision round",
            name => panic!("unknown invalid decision pair {name}"),
        };
        let expected = ssz::DecodeError::BytesInvalid(reason.into());
        assert_eq!(
            DecisionRecovery::new(case.round, case.notice()).unwrap_err(),
            expected
        );
        assert_eq!(
            DecisionRecovery::from_ssz_bytes(&hex::decode(case.ssz).unwrap()).unwrap_err(),
            expected
        );
    }
    for (name, input) in vectors.invalid_wire {
        input.check::<DecisionRecovery>(&name);
    }
    let fault = vectors.key_reveal_fault;
    let raw = hex::decode(fault.ssz).unwrap();
    let record = DecisionRecovery::from_ssz_bytes(&raw).unwrap();
    let locator = record.key_reveal_fault().unwrap();
    assert_eq!((locator.index, locator.stage), (fault.index, fault.stage));
    assert_eq!(record.as_ssz_bytes(), raw);
    assert_eq!(hex::encode(record.tree_hash_root()), fault.root);
}
