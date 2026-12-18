use alloy_primitives::hex;
use metis_protocol::l1::{
    Authority, BeaconPreset, Finality, FinalityConflict, Hex, advancing_anchor, authenticate,
    external,
};
use serde_json::Value;
#[test]
fn fulu_genesis() {
    let auth: Authority =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
    let mut e: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json")).unwrap();
    assert_eq!(
        e["header"]["mixHash"],
        "0x66f7972da2e498ab188dc89ce137dcb44e450e6f1d2f54ca6851605ce95be8c9"
    );
    let anchor = authenticate(&auth, &e).unwrap();
    assert_eq!(
        hex::encode(anchor.execution),
        e["header"]["hash"].as_str().unwrap()[2..]
    );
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
    let slot = &mut bare["light"]["data"]["finalized_header"]["beacon"]["slot"];
    *slot = (slot.as_str().unwrap().parse::<u64>().unwrap() + 1)
        .to_string()
        .into();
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
        "04da30658a7a2c5eb07c67fa903c91b693ac8b7debafe2519c91949ac3db7e77"
    ));
    let archive = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/committee-transition.json.gz");
    let out = std::process::Command::new("gzip")
        .arg("-dc")
        .arg(archive)
        .output()
        .unwrap();
    assert!(out.status.success());
    let e: Value = serde_json::from_slice(&out.stdout).unwrap();
    assert!(authenticate(&auth, &e).is_ok());
    for (path, replacement) in [
        ("/updates", serde_json::json!([])),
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
            "/light/data/finalized_header/execution/state_root",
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
        .join("../../spec/testvectors/gloas-inherit.json.gz");
    let raw = std::process::Command::new("gzip")
        .arg("-dc")
        .arg(archive)
        .output()
        .unwrap();
    assert!(raw.status.success());
    let v: Value = serde_json::from_slice(&raw.stdout).unwrap();
    let a = &serde_json::from_value::<Authority>(v["authority"].clone()).unwrap();
    let mut e = v.clone();
    e["light"] = v["parent"].clone();
    let parent = authenticate(a, &e).unwrap();
    let repeat = serde_json::json!({"Evidence":e});
    assert_eq!(advancing_anchor(a, &parent, &repeat).unwrap(), None);
    e["light"]["data"]["sync_aggregate"] = v["wrongDomain"].clone();
    assert!(authenticate(a, &e).is_err());
    e["light"] = v["upgraded"].clone();
    let upgraded = authenticate(a, &e).unwrap();
    assert_eq!(upgraded, parent);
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
    for (archive, mismatch) in [
        ("prysm-period-one.json.gz", BeaconPreset::Minimal),
        ("minimal/period-one.json.gz", BeaconPreset::Mainnet),
    ] {
        let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../spec/testvectors/checkpoint-history")
            .join(archive);
        let raw = std::process::Command::new("gzip")
            .arg("-dc")
            .arg(path)
            .output()
            .unwrap();
        assert!(raw.status.success());
        let sample: Value = serde_json::from_slice(&raw.stdout).unwrap();
        let authority: Authority = serde_json::from_value(sample["authority"].clone()).unwrap();
        let anchor = authenticate(&authority, &sample["evidence"]).unwrap();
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
        if authority.preset == BeaconPreset::Minimal {
            // Keep the original 32-signer signature: 22 reaches BLS verification, 21 cannot.
            for (mask, reason) in [
                ("0xffff1f00", "insufficient participation"),
                ("0xffff3f00", "wrong committee signature"),
                ("0xffffff", "committee bitvector length"),
            ] {
                let mut malformed = sample["evidence"].clone();
                malformed["light"]["data"]["sync_aggregate"]["sync_committee_bits"] = mask.into();
                assert_eq!(
                    authenticate(&authority, &malformed)
                        .unwrap_err()
                        .to_string(),
                    reason
                );
            }
        }
        let mut wrong = authority.clone();
        wrong.preset = mismatch;
        assert!(authenticate(&wrong, &sample["evidence"]).is_err());
    }
}
