use alloy_primitives::hex;
use metis_protocol::l1::{
    Authority, BeaconPreset, Finality, FinalityConflict, Hex, advancing_anchor, authenticate,
    external,
};
use serde_json::Value;

/// The authority of a JSON document, read as the node reads it.
fn authority(v: &Value) -> serde_json::Result<Authority> {
    serde_json::from_value(v.clone())
}

#[test]
fn gloas_genesis() {
    let document: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
    let auth = authority(&document).unwrap();
    let mut e: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json")).unwrap();
    assert_eq!(
        e["header"]["mixHash"],
        "0x371a1b088ca19a07133eeb71aadb520d35b3857ab2097707c54aaae5f99531e6"
    );
    let anchor = authenticate(&auth, &e).unwrap();
    assert_eq!(
        hex::encode(anchor.execution),
        e["header"]["hash"].as_str().unwrap()[2..]
    );
    for key in ["gloasEpoch", "GloasEpoch"] {
        let mut scheduled = document.clone();
        scheduled[key] = "1".into();
        assert!(authority(&scheduled).is_err());
    }
    let mut delayed = auth.clone();
    delayed.chain.amsterdam_time = Some(1);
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

/// Without the light client an evidence still gives the same Anchor, bound to
/// its execution header, but its finality is the caller's to show.
#[test]
fn external_finality() {
    let auth: Authority =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
    let e: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json")).unwrap();
    let anchor = authenticate(&auth, &e).unwrap();
    assert_eq!(external(&auth, &e).unwrap(), anchor);
    assert_eq!(Finality::External.anchor(&auth, &e).unwrap(), anchor);

    // Only the finalized header and the execution header are read.
    let mut bare = serde_json::json!({ "light": { "version": e["light"]["version"], "data": {
        "finalized_header": e["light"]["data"]["finalized_header"],
    } }, "header": e["header"] });
    assert!(authenticate(&auth, &bare).is_err());
    assert_eq!(external(&auth, &bare).unwrap(), anchor);

    // The execution header is the one the finalized header's body proves, and
    // every field of the Anchor comes from it.
    for field in [
        "baseFeePerGas",
        "stateRoot",
        "timestamp",
        "number",
        "excessBlobGas",
    ] {
        let mut changed = bare.clone();
        changed["header"][field] = "0x11".into();
        assert!(external(&auth, &changed).is_err(), "{field}");
    }

    // The finalized header's body proves the parent of its block, so the
    // execution block is of an earlier slot than the finalized header.
    let executed = e["header"]["slotNumber"].as_str().unwrap();
    let executed = u64::from_str_radix(&executed[2..], 16).unwrap();
    bare["light"]["data"]["finalized_header"]["beacon"]["slot"] = executed.to_string().into();
    assert!(external(&auth, &bare).is_err(), "slot");

    // A successor must advance in slot and in execution number.
    let history = serde_json::json!({ "Evidence": e });
    assert!(
        Finality::External
            .successor(&auth, &anchor, &history)
            .is_err()
    );
    let mut older = anchor.clone();
    older.slot -= 1;
    assert!(
        Finality::External
            .successor(&auth, &older, &history)
            .is_err()
    );
    older.number -= 1;
    assert_eq!(
        Finality::External
            .successor(&auth, &older, &history)
            .unwrap(),
        anchor
    );
}

#[test]
fn committee_transition() {
    let mut auth: Authority =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
    auth.light_client.checkpoint = Hex(hex!(
        "7ae5f5b237cfb77c0f61ac98b0c24b5fc762a2f7735e8a20897e7a991dccf2e3"
    ));
    let archive = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/committee-transition.json");
    let e: Value = serde_json::from_slice(&std::fs::read(archive).unwrap()).unwrap();
    assert!(authenticate(&auth, &e).is_ok());
    let mut empty = e.clone();
    empty["updates"][0] = e["emptyCheckpointUpdate"].clone();
    authenticate(&auth, &empty).unwrap();
    empty["updates"][0]["data"]["finalized_header"]["execution_branch"][0] =
        e["header"]["hash"].clone();
    assert!(authenticate(&auth, &empty).is_err());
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
    let auth: Authority =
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
    let a = &serde_json::from_value::<Authority>(v["authority"].clone()).unwrap();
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
    let auth = authority(&sample["authority"]).unwrap();
    assert_eq!(auth.preset, BeaconPreset::Minimal);
    let anchor = authenticate(&auth, &sample["evidence"]).unwrap();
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
            authenticate(&auth, &malformed).unwrap_err().to_string(),
            reason
        );
    }
    let mut wrong = auth.clone();
    wrong.preset = BeaconPreset::Mainnet;
    assert!(authenticate(&wrong, &sample["evidence"]).is_err());
}

#[test]
fn hoodi_checkpoint_boundary() {
    let mut e: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/hoodi-boundary.json"
    ))
    .unwrap();
    e["executionGenesis"] =
        serde_json::from_str(include_str!("../../../spec/testvectors/hoodi-genesis.json")).unwrap();
    let auth = &authority(&e["authority"]).unwrap();
    let result = authenticate(auth, &e).unwrap();
    assert_eq!(result.time, 1_797_361_944);
    assert_eq!(result.fork_version, [0x80, 0, 9, 0x10]);
    for (path, replacement) in [
        ("/authority/genesis", e["header"]["hash"].clone()),
        ("/authority/chain/chainId", 1.into()),
        ("/authority/chain/amsterdamTime", 0.into()),
        (
            "/authority/beaconGenesis/genesis_validators_root",
            e["header"]["hash"].clone(),
        ),
        ("/authority/preset", "minimal".into()),
        ("/authority/slotSeconds", 3.into()),
        (
            "/authority/lightClient/Checkpoint",
            e["header"]["hash"].clone(),
        ),
        ("/authority/lightClient/ForkVersion", "0x070b81ed".into()),
        ("/executionGenesis/timestamp", "0x1".into()),
        ("/bootstrap/data/header/beacon/slot", "4595711".into()),
    ] {
        let mut bad = e.clone();
        *bad.pointer_mut(path).unwrap() = replacement;
        let accepted =
            authority(&bad["authority"]).is_ok_and(|auth| authenticate(&auth, &bad).is_ok());
        assert!(!accepted, "{path}");
    }
    let mut early = e.clone();
    early["header"] = e["before"]["header"].clone();
    early["light"] = e["before"]["light"].clone();
    assert_eq!(
        authenticate(auth, &early).unwrap_err().to_string(),
        "execution timestamp"
    );
}
