use alloy_primitives::hex;
use metis_protocol::l1::{FinalityConflict, advancing_anchor, authenticate};
use serde_json::Value;
#[test]
fn gloas_genesis() {
    let auth: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
    let mut e: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json")).unwrap();
    assert_eq!(
        e["header"]["mixHash"],
        "0xd2d53266db31ec6f49cd9e152b478463427d986e594b03236725dd7603c82d80"
    );
    let anchor = authenticate(&auth, &e).unwrap();
    assert_eq!(
        hex::encode(anchor.execution),
        e["header"]["hash"].as_str().unwrap()[2..]
    );
    for key in ["gloasEpoch", "GloasEpoch"] {
        let mut scheduled = auth.clone();
        scheduled[key] = "1".into();
        assert!(authenticate(&scheduled, &e).is_err());
    }
    let mut delayed = auth.clone();
    delayed["chain"]["amsterdamTime"] = 1.into();
    assert!(authenticate(&delayed, &e).is_err());
    let mut legacy = e.clone();
    legacy["bootstrap"]["version"] = "fulu".into();
    assert!(authenticate(&auth, &legacy).is_err());
    legacy = e.clone();
    legacy["header"]["blockAccessListHash"] = Value::Null;
    legacy["header"]["slotNumber"] = Value::Null;
    assert!(authenticate(&auth, &legacy).is_err());
    e["header"]["baseFeePerGas"] = "0x11".into();
    assert!(authenticate(&auth, &e).is_err());
}

#[test]
fn committee_transition() {
    let mut auth: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
    auth["lightClient"]["Checkpoint"] =
        "0x9d1cf17e894113d1585e8feb027125bdd70b2f6fc827e31a2bb27f1e5f9ae6b1".into();
    let archive = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/committee-transition.json");
    let e: Value = serde_json::from_slice(&std::fs::read(archive).unwrap()).unwrap();
    assert!(authenticate(&auth, &e).is_ok());
    for (path, replacement) in [
        ("/updates", serde_json::json!([])),
        ("/updates/0", e["zeroCheckpointUpdate"].clone()),
        (
            "/updates/0/data/sync_aggregate",
            e["nextCommitteeTransition"].clone(),
        ),
        (
            "/light/data/sync_aggregate",
            e["priorCommitteeFinality"].clone(),
        ),
        (
            "/light/data/finality_branch/0",
            serde_json::json!(format!("0x{}", "00".repeat(32))),
        ),
        (
            "/light/data/finalized_header/execution_block_hash",
            serde_json::json!(format!("0x{}", "ff".repeat(32))),
        ),
    ] {
        let mut bad = e.clone();
        *bad.pointer_mut(path).unwrap() = replacement;
        assert!(authenticate(&auth, &bad).is_err(), "{path}");
    }
}

#[test]
fn normalized_state_branches_and_exact_payload_branches() {
    let auth: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
    let evidence: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json")).unwrap();
    let expected = authenticate(&auth, &evidence).unwrap();
    for (path, normalized) in [
        ("/bootstrap/data/current_sync_committee_branch", true),
        ("/light/data/finality_branch", true),
        ("/light/data/finalized_header/execution_branch", false),
    ] {
        let mut padded = evidence.clone();
        let branch = padded.pointer_mut(path).unwrap().as_array_mut().unwrap();
        branch.insert(0, serde_json::json!(format!("0x{}", "00".repeat(32))));
        let verified = authenticate(&auth, &padded);
        if normalized {
            assert_eq!(verified.unwrap(), expected, "{path}");
        } else {
            assert!(verified.is_err(), "{path}");
        }
        padded.pointer_mut(path).unwrap()[0] = serde_json::json!(format!("0x{}", "01".repeat(32)));
        assert!(authenticate(&auth, &padded).is_err(), "{path}");
    }
}

#[test]
fn gloas_inherit_and_skipped_signature_slots() {
    let archive = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/gloas-inherit.json");
    let v: Value = serde_json::from_slice(&std::fs::read(archive).unwrap()).unwrap();
    let a = &v["authority"];
    let mut e = v.clone();
    e["light"] = v["parent"].clone();
    let parent = authenticate(a, &e).unwrap();
    let repeat = serde_json::json!({"Evidence":e});
    assert_eq!(advancing_anchor(a, &parent, &repeat).unwrap(), None);
    e["light"]["data"]["sync_aggregate"] = v["wrongDomain"].clone();
    assert!(authenticate(a, &e).is_err());
    e["light"] = v["child"].clone();
    let observed = authenticate(a, &e).unwrap();
    let mut sibling = e.clone();
    sibling["light"] = v["sibling"].clone();
    let signed_sibling = serde_json::json!({"Evidence":sibling});
    assert_eq!(advancing_anchor(a, &parent, &signed_sibling).unwrap(), None);
    assert!(
        advancing_anchor(a, &observed, &signed_sibling)
            .unwrap_err()
            .is::<FinalityConflict>()
    );
    let mut fork = e.clone();
    fork["light"] = v["executionConflict"].clone();
    let mut conflicting = serde_json::json!({"Evidence":fork});
    assert!(
        !advancing_anchor(a, &parent, &conflicting)
            .unwrap_err()
            .is::<FinalityConflict>()
    );
    conflicting["Evidence"]["header"] = v["conflictingHeader"].clone();
    assert!(
        advancing_anchor(a, &parent, &conflicting)
            .unwrap_err()
            .is::<FinalityConflict>()
    );
    let mut history = serde_json::json!({"Evidence":e});
    assert_eq!(advancing_anchor(a, &parent, &history).unwrap(), None);
    history["Beacon"] = serde_json::json!([v["parent"]["data"]["finalized_header"]["beacon"]]);
    assert!(
        !advancing_anchor(a, &parent, &history)
            .unwrap_err()
            .is::<FinalityConflict>()
    );
    history["Evidence"]["light"] = v["divergent"].clone();
    history["Beacon"] = Value::Null;
    assert!(
        !advancing_anchor(a, &parent, &history)
            .unwrap_err()
            .is::<FinalityConflict>()
    );
    history["Beacon"] = serde_json::json!([v["conflictingAncestor"]]);
    assert!(authenticate(a, &history["Evidence"]).is_ok());
    assert!(
        advancing_anchor(a, &parent, &history)
            .unwrap_err()
            .is::<FinalityConflict>()
    );
}

#[test]
fn prysm_period_one_finality() {
    let sample: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/checkpoint-history/minimal/period-one.json"
    ))
    .unwrap();
    assert_eq!(sample["authority"]["preset"], "minimal");
    let anchor = authenticate(&sample["authority"], &sample["evidence"]).unwrap();
    let reference = &sample["reference"];
    assert_eq!(anchor.slot, reference["beaconSlot"].as_u64().unwrap());
    assert_eq!(
        anchor.number,
        reference["executionNumber"].as_u64().unwrap()
    );
    assert_eq!(
        format!("0x{}", hex::encode(anchor.finalized)),
        reference["beaconRoot"]
    );
    assert_eq!(
        format!("0x{}", hex::encode(anchor.execution)),
        reference["executionHash"]
    );

    // Keep the original 32-signer signature: 22 reaches BLS verification, 21 cannot.
    for (mask, reason) in [
        ("0xffff1f00", "insufficient participation"),
        ("0xffff3f00", "wrong committee signature"),
        ("0xffffff", "committee bitvector length"),
    ] {
        let mut malformed = sample["evidence"].clone();
        malformed["light"]["data"]["sync_aggregate"]["sync_committee_bits"] = mask.into();
        assert_eq!(
            authenticate(&sample["authority"], &malformed)
                .unwrap_err()
                .to_string(),
            reason
        );
    }
    let mut wrong = sample["authority"].clone();
    wrong["preset"] = "mainnet".into();
    assert!(authenticate(&wrong, &sample["evidence"]).is_err());
}
