use alloy_primitives::hex;
use metis_protocol::l1::{
    Authority, Finality, FinalityConflict, advancing_anchor, authenticate, decode_authority,
};
use serde_json::Value;
#[test]
fn gloas_genesis() {
    let auth: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json")).unwrap();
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
        "0x7ae5f5b237cfb77c0f61ac98b0c24b5fc762a2f7735e8a20897e7a991dccf2e3".into();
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

#[test]
fn hoodi_checkpoint_boundary() {
    let mut e: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/hoodi-boundary.json"
    ))
    .unwrap();
    e["executionGenesis"] =
        serde_json::from_str(include_str!("../../../spec/testvectors/hoodi-genesis.json")).unwrap();
    let auth = &e["authority"];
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
        assert!(authenticate(&bad["authority"], &bad).is_err(), "{path}");
    }
    let mut early = e.clone();
    early["header"] = e["before"]["header"].clone();
    early["light"] = e["before"]["light"].clone();
    assert_eq!(
        authenticate(auth, &early).unwrap_err().to_string(),
        "execution timestamp"
    );
}

#[test]
fn authority_files() -> anyhow::Result<()> {
    use alloy_primitives::{B256, U256};
    use metis_protocol::ProtocolVersion;

    let cases: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/l1-authority/cases.json"
    ))?;
    let dev: Value = serde_json::from_str(include_str!("../../../spec/genesis/authority.json"))?;
    let evidence: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
    let mut hoodi: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/hoodi-boundary.json"
    ))?;
    hoodi["executionGenesis"] =
        serde_json::from_str(include_str!("../../../spec/testvectors/hoodi-genesis.json"))?;
    let legacy: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/checkpoint-history/prysm-committee.json"
    ))?;
    let mut priced: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/gloas-inherit.json"))?;
    priced["light"] = priced["executionConflict"].take();
    priced["header"] = priced["conflictingHeader"].take();

    for (group, source, proof) in [
        ("development", &dev, &evidence),
        ("hoodi", &hoodi["authority"], &hoodi),
        ("mainnetPreset", &legacy["authority"], &legacy["evidence"]),
        ("nonzero", &priced["authority"], &priced),
    ] {
        let rows = cases[group].as_array().unwrap();
        assert!(!rows.is_empty());
        for row in rows {
            let name = &row["name"];
            let mut auth = source.clone();
            if let Some(paths) = row["omit"].as_array() {
                for path in paths {
                    let (parent, key) = path.as_str().unwrap().rsplit_once('/').unwrap();
                    auth.pointer_mut(parent)
                        .unwrap()
                        .as_object_mut()
                        .unwrap()
                        .remove(key)
                        .unwrap();
                }
            }
            if let Some(set) = row["set"].as_object() {
                for (path, value) in set {
                    let (parent, key) = path.rsplit_once('/').unwrap();
                    auth.pointer_mut(parent).unwrap()[key] = value.clone();
                }
            }
            let mut raw = serde_json::to_string(&auth)?;
            // Preserve the exact number token or duplicate member on the wire.
            if let Some(edit) = row["replace"].as_array() {
                let before = edit[0].as_str().unwrap();
                assert!(raw.contains(before), "{name}: missing {before}");
                raw = raw.replacen(before, edit[1].as_str().unwrap(), 1);
            }
            let result = decode_authority(raw.as_bytes())
                .map_err(anyhow::Error::from)
                .and_then(|auth| authenticate(&auth, proof));
            if let Some(reason) = row["reject"].as_str() {
                let err = result
                    .err()
                    .unwrap_or_else(|| panic!("{name} accepted"))
                    .to_string();
                assert!(err.contains(reason), "{name}: expected {reason}, got {err}");
            } else {
                let anchor = result?;
                assert_eq!(
                    B256::from(anchor.execution),
                    serde_json::from_value::<B256>(proof["header"]["hash"].clone())?,
                    "{name}"
                );
                assert_eq!(
                    anchor.blob_fee,
                    U256::from(row["fee"].as_u64().unwrap()),
                    "{name}"
                );
            }
        }
    }

    let version = ProtocolVersion::V1.rules()?.auth_version.0;
    let roots: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/l1-authority/roots.json"
    ))?;
    for (name, file, source, proof) in [
        (
            "development",
            include_bytes!("../../../spec/testvectors/l1-authority/development.json").as_slice(),
            &dev,
            &evidence,
        ),
        (
            "hoodi",
            include_bytes!("../../../spec/testvectors/l1-authority/hoodi.json").as_slice(),
            &hoodi["authority"],
            &hoodi,
        ),
    ] {
        let export = decode_authority(file)?;
        let original = authenticate(source, proof)?;
        let trusted = Authority::parse(&export)?;
        assert_eq!(trusted.as_json(), source, "{name}");
        let anchor = trusted.authenticate(proof)?;
        assert_eq!(anchor, original);
        let expected: B256 = serde_json::from_value(roots[name].clone())?;
        assert_eq!(anchor.value_root(&export, version)?, expected.0);
        assert_eq!(original.value_root(source, version)?, expected.0);
    }
    Ok(())
}

#[test]
fn published_schedule_and_successor() -> anyhow::Result<()> {
    let auth = Authority::from_json(&decode_authority(include_bytes!(
        "../../../spec/genesis/authority.json"
    ))?)?;
    let evidence: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
    let published = auth.authenticate(&evidence)?;
    auth.check_published_schedule(&published)?;

    // The fixture's execution payload is at slot 15 under Beacon slot 16.
    // Reopen the committed fields directly, without another evidence parse.
    let mut wrong = published.clone();
    wrong.slot = 15;
    assert!(auth.check_published_schedule(&wrong).is_err());
    wrong = published.clone();
    wrong.time += 1;
    assert!(auth.check_published_schedule(&wrong).is_err());
    wrong = published.clone();
    wrong.fork_version[0] ^= 1;
    assert!(auth.check_published_schedule(&wrong).is_err());

    // Isolate the State relation's ordering check from the History proof.
    let history = serde_json::json!({ "Evidence": evidence });
    for (slot, number, advances) in [(15, 0, true), (16, 0, false), (15, 1, false)] {
        let mut parent = published.clone();
        parent.slot = slot;
        parent.number = number;
        let next = Finality::External.successor(&auth, &parent, &history);
        assert_eq!(next.is_ok(), advances, "slot {slot}, execution {number}");
    }
    Ok(())
}

#[test]
fn external_finality() {
    let auth: Value =
        decode_authority(include_bytes!("../../../spec/genesis/authority.json")).unwrap();
    let e: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json")).unwrap();
    let trusted = Authority::parse(&auth).unwrap();

    // Both modes give the same anchor for a valid source.
    let light = Finality::LightClient.anchor(&trusted, &e).unwrap();
    let external = Finality::External.anchor(&trusted, &e).unwrap();
    assert_eq!(external, light);

    // External reads no bootstrap, so a bootstrap the light client rejects
    // still gives the anchor of the finalized execution header.
    let mut bootstrap = e.clone();
    bootstrap["bootstrap"]["version"] = "fulu".into();
    assert!(Finality::LightClient.anchor(&trusted, &bootstrap).is_err());
    assert_eq!(
        Finality::External.anchor(&trusted, &bootstrap).unwrap(),
        light
    );

    // The execution header must be the one the finalized header names.
    let mut header = e.clone();
    header["header"]["baseFeePerGas"] = "0x11".into();
    assert!(Finality::External.anchor(&trusted, &header).is_err());

    // The finalized fork is still checked.
    let mut fork = e.clone();
    fork["light"]["version"] = "fulu".into();
    assert!(Finality::External.anchor(&trusted, &fork).is_err());
}

/// `Authority::from_json` keeps the network file it parses. The prover
/// serializes its config as that file and hashes it, so the file must come
/// back unchanged from `as_json`, and parsing it again must give the same
/// `Authority`.
#[test]
fn authority_json_round_trips() {
    let file: Value =
        decode_authority(include_bytes!("../../../spec/genesis/authority.json")).unwrap();
    let authority = Authority::from_json(&file).unwrap();
    assert_eq!(authority.as_json(), &file);
    assert_eq!(
        Authority::from_json(authority.as_json()).unwrap(),
        authority
    );
}

/// Each edit in the shared invalid-authority fixture is rejected by the
/// Rust reader for the field the Go node test also names.
#[test]
fn invalid_authority_fixture() {
    let file: Value =
        decode_authority(include_bytes!("../../../spec/genesis/authority.json")).unwrap();
    let invalid: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/invalid-authority.json"
    ))
    .unwrap();
    for edit in invalid["edits"].as_array().unwrap() {
        let pointer = edit["pointer"].as_str().unwrap();
        let field = edit["field"].as_str().unwrap();
        let mut edited = file.clone();
        let (parent, key) = pointer.rsplit_once('/').unwrap();
        let object = edited.pointer_mut(parent).unwrap().as_object_mut().unwrap();
        match edit["op"].as_str().unwrap() {
            "set" => {
                assert!(object.contains_key(key), "{pointer}");
                object.insert(key.to_string(), edit["value"].clone());
            }
            "add" => {
                assert!(
                    object
                        .insert(key.to_string(), edit["value"].clone())
                        .is_none(),
                    "{pointer}"
                );
            }
            op => panic!("unknown edit {op}"),
        }
        let err = Authority::parse(&edited).unwrap_err().to_string();
        assert!(err.contains(field), "{pointer}: {err}");
        match edit["reason"].as_str().unwrap() {
            "unknown" => assert!(err.contains("unknown"), "{pointer}: {err}"),
            "negative" | "zero" => {
                let want = match key {
                    "target" => "target < 0",
                    "max" => "max < 0",
                    "baseFeeUpdateFraction" => "update fraction",
                    key => panic!("no reason for {key}"),
                };
                assert!(err.contains(want), "{pointer}: {err}");
            }
            reason => panic!("unknown reason {reason}"),
        }
    }
}

/// `authority_words` reads the fields of the dev authority file that the
/// prover hashes, and `authority_hash` is the keccak of their ABI encoding.
/// Changing a field the replay reads changes the hash.
#[test]
fn authority_words_follow_the_file() {
    use alloy_sol_types::SolValue;
    use metis_protocol::l1::{L1_AUTHORITY_TAG, authority_hash, authority_words};

    let file: Value =
        decode_authority(include_bytes!("../../../spec/genesis/authority.json")).unwrap();
    let authority = Authority::from_json(&file).unwrap();
    let words = authority_words(&authority);

    assert_eq!(words.tag, alloy_primitives::keccak256(L1_AUTHORITY_TAG));
    assert_eq!(words.chainId, file["chain"]["chainId"].as_u64().unwrap());
    assert_eq!(words.blobForks.len(), 7);
    assert_eq!(
        words.hasAmsterdam,
        !file["chain"]["amsterdamTime"].is_null()
    );
    assert_eq!(
        authority_hash(&authority),
        alloy_primitives::keccak256(words.abi_encode())
    );

    let mut other = file.clone();
    let checkpoint = other["lightClient"]["Checkpoint"]
        .as_str()
        .unwrap()
        .to_owned();
    let last = if checkpoint.ends_with("00") {
        "01"
    } else {
        "00"
    };
    other["lightClient"]["Checkpoint"] =
        serde_json::json!(format!("{}{}", &checkpoint[..checkpoint.len() - 2], last));
    let other = Authority::from_json(&other).unwrap();
    assert_ne!(authority_words(&other).checkpoint, words.checkpoint);
    assert_ne!(authority_hash(&other), authority_hash(&authority));
}

/// The words and their hash come from the Prover's Solidity encoding
/// (`l1AuthorityWords` and `l1AuthorityHash` of `MetisConfig.sol`), not from
/// this crate. The layout, the order of the forks and the zero words of absent
/// values are fixed by them.
#[test]
fn authority_words_match_independent_vector() {
    use alloy_sol_types::SolValue;
    use metis_protocol::l1::{authority_hash, authority_words};

    let file: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/l1-authority/authority-words.json"
    ))
    .unwrap();
    let vectors = file["vectors"].as_array().unwrap();
    assert_eq!(vectors.len(), 2);
    for vector in vectors {
        let words: Vec<alloy_primitives::B256> =
            serde_json::from_value(vector["words"].clone()).unwrap();
        let hash: alloy_primitives::B256 = serde_json::from_value(vector["hash"].clone()).unwrap();
        assert_eq!(words.len(), 48);

        let authority = match vector["authority_file"].as_str() {
            Some(name) => {
                let path = format!(
                    "{}/../../spec/testvectors/l1-authority/{name}",
                    env!("CARGO_MANIFEST_DIR")
                );
                let network = decode_authority(&std::fs::read(path).unwrap()).unwrap();
                Authority::from_json(&network).unwrap()
            }
            None => Authority::from_json(&vector["authority"]).unwrap(),
        };
        let encoded = authority_words(&authority).abi_encode();
        assert_eq!(encoded.len(), 48 * 32);
        for (i, (word, expected)) in encoded.chunks(32).zip(&words).enumerate() {
            assert_eq!(word, expected.as_slice(), "{} word {i}", vector["name"]);
        }
        assert_eq!(authority_hash(&authority), hash, "{}", vector["name"]);
    }
}
