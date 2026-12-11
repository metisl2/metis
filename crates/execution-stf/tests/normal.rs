#[path = "../../test-support/archive.rs"]
mod archive;
use alloy_primitives::{B256, Bytes, U256};
use alloy_rlp::{Header, PayloadView, decode_exact, encode};
use anyhow::{Result, ensure};
use archive::Fixture;
use metis_execution_stf::{Public, normal, replay};
use metis_protocol::normal::{Input, ReplayRecord};
use ssz::Decode;
use std::{path::Path, process::Command};

fn rlp_list(mut raw: &[u8]) -> Result<Vec<&[u8]>> {
    let PayloadView::List(items) = Header::decode_raw(&mut raw)? else {
        anyhow::bail!("expected RLP list");
    };
    ensure!(raw.is_empty(), "trailing RLP data");
    Ok(items)
}

fn encode_raw_list(items: &[&[u8]]) -> Vec<u8> {
    let mut encoded = Vec::new();
    Header {
        list: true,
        payload_length: items.iter().map(|item| item.len()).sum(),
    }
    .encode(&mut encoded);
    for item in items {
        encoded.extend_from_slice(item);
    }
    encoded
}

#[test]
fn signed_normals() -> Result<()> {
    for (sample, height, public) in [
        ("wallet-interval", 8, "normal-public.json"),
        ("full-block-interval", 4, "public.json"),
        ("state-block-interval", 4, "public.json"),
    ] {
        check(sample, height, public)?;
    }
    Ok(())
}
fn check(sample: &str, height: u64, public: &str) -> Result<()> {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors")
        .join(sample);
    let history = Fixture::open(dir.join("history.tar.gz"), None)?;
    let read = |name: &str| history.read(name);
    let r = ReplayRecord::from_ssz_bytes(&read(&format!("{height}.ssz"))?).unwrap();
    let parent = ReplayRecord::from_ssz_bytes(&read(&format!("{}.ssz", height - 1))?).unwrap();
    let input = Input::from_ssz_bytes(&r.original_input).unwrap();
    let txs: Vec<_> = input
        .transactions
        .iter()
        .map(|raw| Bytes::copy_from_slice(raw))
        .collect();
    let (header, withdrawals, requests) = if sample == "wallet-interval" {
        (
            Bytes::from(read(&format!("{height}.header.rlp"))?),
            vec![],
            vec![],
        )
    } else {
        let export: serde_json::Value =
            serde_json::from_slice(&std::fs::read(dir.join("normal.json"))?)?;
        (
            serde_json::from_value(export["Header"].clone())?,
            serde_json::from_value::<Vec<alloy_eips::eip4895::Withdrawal>>(
                export["Withdrawals"].clone(),
            )?,
            serde_json::from_value::<Vec<Bytes>>(export["Requests"].clone())?,
        )
    };
    let witness = read(&format!("{height}.witness.rlp"))?;
    let native = metis_protocol::native::NativeParent::open(
        metis_protocol::NetworkInstanceID(metis_protocol::Hash(r.header.network_id)),
        metis_protocol::Hash(parent.header.consensus_root),
        &witness,
    )?;
    let authority = serde_json::from_slice(&read("authority.json")?)?;
    let evidence = serde_json::from_slice(&read("evidence.json")?)?;
    let mut anchor = metis_protocol::l1::authenticate(&authority, &evidence)?;
    if sample == "wallet-interval" {
        let history = serde_json::from_slice(&read("1.history.json")?)?;
        anchor = metis_protocol::l1::successor(&authority, &anchor, &history)?;
    }
    let price = native.price(&anchor).try_into()?;
    let penalty = native.penalty_gwei();
    let profile: serde_json::Value =
        serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let hub: alloy_primitives::Address =
        serde_json::from_value(profile["SystemAddresses"]["L2RequestHub"].clone())?;
    let mut items = Vec::new();
    let reveal_bytes = input.key_reveal_request_bytes();
    for prefix in &requests {
        if prefix.first() == Some(&metis_protocol::hub::KEY_REVEAL_TYPE) {
            ensure!(
                prefix[1..] == reveal_bytes,
                "key reveals differ from candidate"
            );
            continue;
        }
        ensure!(
            prefix.first() == Some(&metis_protocol::hub::REQUEST_TYPE),
            "unknown request"
        );
        items.extend(metis_protocol::hub::decode_prefix(&prefix[1..], 0)?);
    }
    let effects = native.apply(
        &r.replay_inputs(),
        Some(&r.key_reveal_witnesses),
        &items,
        hub.0.0,
        None,
        None,
    )?;
    assert_eq!(effects.root.0, r.header.consensus_root);
    assert_eq!(effects.withdrawals, withdrawals);
    let context = || normal::Context {
        outbox_domain: None,
        parent_hash: parent.header.execution_hash.into(),
        execution_hash: r.header.execution_hash.into(),
        chain_id: 761001,
        execution_genesis: 0,
        da_price: price,
        penalty_gwei: penalty,
        upgrades: [0, 0],
        release_code: &[],
        projection: None,
        origin_storage_root: None,
        withdrawals: &withdrawals,
        key_reveal_bytes: &reveal_bytes,
        deposit_outcomes: &effects.deposit_outcomes,
    };
    let joint = || replay::ReplayContext {
        outbox_domain: None,
        instance: r.header.network_id.into(),
        chain_id: 761001,
        execution_genesis: 0,
        upgrades: [0, 0],
        release_code: &[],
        publication_plan: r.open.publication_plan.into(),
        updated_source: None,
        projection: None,
        origin_storage_root: None,
        da_price: price,
    };
    let record = read(&format!("{height}.ssz"))?;
    let verify = |raw: &[u8]| {
        replay::verify(
            &parent.head(r.open.parent.e, r.open.parent.execution_root),
            joint(),
            raw,
            &witness,
            &header,
            &requests,
        )
    };
    if sample == "wallet-interval" {
        use ssz::Encode;
        let el: alloy_consensus::Header = decode_exact(&header)?;
        let mut wrong_number = el.clone();
        wrong_number.number += 1;
        let mut wrong_root = el;
        wrong_root.state_root = B256::ZERO;
        for (bad, reason) in [
            (wrong_number, "execution height mismatch"),
            (wrong_root, "execution root mismatch"),
        ] {
            let mut authenticated = context();
            authenticated.execution_hash = bad.hash_slow();
            assert_eq!(
                normal::execute(authenticated, &encode(&bad), &txs, &witness)
                    .unwrap_err()
                    .to_string(),
                reason
            );
        }
        let mut stale = joint();
        stale.origin_storage_root = Some(B256::ZERO);
        assert_eq!(
            replay::verify(
                &parent.head(r.open.parent.e, r.open.parent.execution_root),
                stale,
                &record,
                &witness,
                &header,
                &requests
            )
            .unwrap_err()
            .to_string(),
            "L1Origin differs from authenticated parent mirror"
        );
        let mut wrong = ReplayRecord::from_ssz_bytes(&record).unwrap();
        wrong.open.open_time = u64::MAX - 7;
        wrong.open.bid_deadline = wrong.open.open_time + 2;
        wrong.open.selection_deadline = wrong.open.bid_deadline + 1;
        assert_eq!(
            verify(&wrong.as_ssz_bytes()).unwrap_err().to_string(),
            "invalid frozen Open context"
        );
        let mut wrong = ReplayRecord::from_ssz_bytes(&record).unwrap();
        wrong.signature[0] ^= 1;
        assert_eq!(
            verify(&wrong.as_ssz_bytes()).unwrap_err().to_string(),
            "invalid native signature"
        );
    }
    let (_, result) = verify(&record)?;
    let result = result.expect("NORMAL result");
    let expected: Public = serde_json::from_slice(&std::fs::read(dir.join(public))?)?;
    assert_eq!(
        result.results,
        expected
            .results
            .into_iter()
            .map(|tx| tx.receipt)
            .collect::<Vec<_>>()
    );
    assert_eq!(result.environment, expected.environment.block);
    assert_eq!(
        (result.execution_gas, result.state_gas),
        (expected.execution_gas, expected.state_gas)
    );
    assert_eq!(
        result.post_root,
        alloy_rlp::decode_exact::<alloy_consensus::Header>(&header)?.state_root
    );
    assert_eq!(
        normal::execute(context(), &header, &txs[..1], &witness)
            .unwrap_err()
            .to_string(),
        "transaction root mismatch"
    );
    assert_eq!(
        normal::execute(
            context(),
            &header,
            &txs,
            &read(&format!("{}.witness.rlp", height - 1))?
        )
        .unwrap_err()
        .to_string(),
        "Witness parent mismatch"
    );
    Ok(())
}

fn check_key_reveal_openings(
    range: &mut replay::RangeReplay,
    record: &[u8],
    instance: [u8; 32],
    sequence: u64,
    witness: &[u8],
    pending_required: bool,
) -> Result<()> {
    use anyhow::Context;
    let parent = range.head().clone();
    let sections = rlp_list(witness)?;
    let frontier = rlp_list(sections[2])?;
    let leaves = rlp_list(frontier[0])?;
    let mut domain = [0; 32];
    domain[..b"METIS_STATE_KEY".len()].copy_from_slice(b"METIS_STATE_KEY");
    // Derive the request paths from spec/state/keyspace.json.
    for (namespace, name, required) in [
        (18u16, "request status", true),
        (23, "pending request", pending_required),
    ] {
        let path = alloy_primitives::keccak256(
            [
                &domain[..],
                &instance,
                &namespace.to_le_bytes(),
                &sequence.to_le_bytes(),
            ]
            .concat(),
        );
        let opening = leaves.iter().enumerate().find_map(|(index, leaf)| {
            let row = rlp_list(leaf).ok()?;
            (decode_exact::<B256>(row[0]).ok()? == path).then_some((index, row))
        });
        if !required {
            ensure!(
                opening.is_none(),
                "unexpected {name} opening for terminal request"
            );
            continue;
        }
        let (index, row) = opening.with_context(|| format!("missing expected {name} opening"))?;
        let mut corrupted = decode_exact::<Bytes>(row[2])?.to_vec();
        corrupted[0] ^= 1;
        for (data, error) in [
            (&[][..], "invalid native ledger SSZ"),
            (&corrupted, "native preimage commitment mismatch"),
        ] {
            let encoded_data = encode(data);
            let mut row = row.clone();
            row[2] = &encoded_data;
            let row_bytes = encode_raw_list(&row);
            let mut leaves = leaves.clone();
            leaves[index] = &row_bytes;
            let leaf_bytes = encode_raw_list(&leaves);
            let mut frontier = frontier.clone();
            frontier[0] = &leaf_bytes;
            let frontier_bytes = encode_raw_list(&frontier);
            let mut sections = sections.clone();
            sections[2] = &frontier_bytes;
            assert_eq!(
                range
                    .advance(record, &encode_raw_list(&sections), &[], &[], &[], None)
                    .unwrap_err()
                    .to_string(),
                error,
                "{name} opening"
            );
            assert_eq!(range.head(), &parent);
        }
    }
    Ok(())
}

fn check_key_reveal_evidence(
    range: &mut replay::RangeReplay,
    record: &[u8],
    r: &ReplayRecord,
    witness: &[u8],
) -> Result<()> {
    use anyhow::Context;
    use ssz::Encode;
    let parent = range.head().clone();
    let input = Input::from_ssz_bytes(&r.original_input).unwrap();
    let last = input.key_reveals.last().context("missing last reveal")?;
    check_key_reveal_openings(
        range,
        record,
        r.header.network_id,
        last.sequence,
        witness,
        true,
    )?;
    let mut changed = ReplayRecord::from_ssz_bytes(record).unwrap();
    changed.winner.signature[0] ^= 1;
    let bad_signature = changed.as_ssz_bytes();
    changed.winner.signature[0] ^= 1;
    let mut substituted = changed.original_input.to_vec();
    *substituted.last_mut().unwrap() ^= 1;
    changed.original_input = substituted.try_into().unwrap();
    for (raw, error) in [
        (bad_signature, "invalid native signature"),
        (changed.as_ssz_bytes(), "unattributable reveal bytes"),
    ] {
        assert_eq!(
            range
                .advance(&raw, witness, &[], &[], &[], None)
                .unwrap_err()
                .to_string(),
            error
        );
        assert_eq!(range.head(), &parent);
    }

    check_key_reveal_classifier(r, input, witness)
}

fn check_key_reveal_classifier(r: &ReplayRecord, input: Input, witness: &[u8]) -> Result<()> {
    use metis_protocol::{Hash, NetworkInstanceID, native::NativeParent};
    use metis_protocol::{
        key_reveal::{KeyRevealFaultLocator, KeyRevealFaultStage},
        normal::DecisionEvidence,
    };
    use ssz::Encode;
    let profile: serde_json::Value =
        serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let hub: alloy_primitives::Address =
        serde_json::from_value(profile["SystemAddresses"]["L2RequestHub"].clone())?;
    let apply = |record: &ReplayRecord| {
        NativeParent::open(
            NetworkInstanceID(Hash(r.header.network_id)),
            Hash(r.open.parent.consensus_root),
            witness,
        )?
        .apply(
            &record.replay_inputs(),
            Some(&record.key_reveal_witnesses),
            &[],
            hub.0.0,
            None,
            None,
        )
    };
    let first = input.key_reveals[0].clone();
    let second = input.key_reveals[1].clone();
    let mut zero = first.clone();
    zero.sequence = 0;
    let mut unconsumed = first.clone();
    unconsumed.sequence = input.key_reveals.len() as u64 + 1;
    let mut algorithm = first.clone();
    algorithm.algorithm += 1;
    let mut wrong_key = first.clone();
    wrong_key.key_id = second.key_id;
    let mut wrong_witness = r.key_reveal_witnesses[0].clone();
    wrong_witness.proof = r.key_reveal_witnesses[1].proof.clone();
    wrong_witness.reveal.pop_commitment =
        metis_protocol::key_reveal::key_reveal_pop_commitment(&wrong_witness.proof)?;
    let mut short_witness = r.key_reveal_witnesses[0].clone();
    short_witness.proof = short_witness.proof[..short_witness.proof.len() - 1]
        .to_vec()
        .try_into()?;
    short_witness.reveal.pop_commitment =
        metis_protocol::key_reveal::key_reveal_pop_commitment(&short_witness.proof)?;
    let mut input = input;
    let last_invalid = input.key_reveals.clone();
    let mut changed = ReplayRecord::from_ssz_bytes(&r.as_ssz_bytes()).unwrap();
    for (name, reveals, index, stage) in [
        (
            "repeated sequence",
            vec![first.clone(), first.clone()],
            1,
            KeyRevealFaultStage::Sequence,
        ),
        (
            "descending sequence",
            vec![second.clone(), first.clone()],
            1,
            KeyRevealFaultStage::Sequence,
        ),
        (
            "zero sequence",
            vec![zero],
            0,
            KeyRevealFaultStage::Sequence,
        ),
        (
            "unconsumed sequence",
            vec![unconsumed],
            0,
            KeyRevealFaultStage::Cursor,
        ),
        (
            "algorithm ineligible for the committed KeyID",
            vec![algorithm],
            0,
            KeyRevealFaultStage::Algorithm,
        ),
        (
            "KeyID mismatch",
            vec![wrong_key],
            0,
            KeyRevealFaultStage::KeyId,
        ),
        (
            "proof bound to another request",
            vec![wrong_witness.reveal.clone()],
            0,
            KeyRevealFaultStage::PoP,
        ),
        (
            "incorrect proof length",
            vec![short_witness.reveal.clone()],
            0,
            KeyRevealFaultStage::PoP,
        ),
    ] {
        changed.key_reveal_witnesses = match name {
            "descending sequence" => vec![r.key_reveal_witnesses[1].clone()],
            "proof bound to another request" => vec![wrong_witness.clone()],
            "incorrect proof length" => vec![short_witness.clone()],
            "repeated sequence" => vec![r.key_reveal_witnesses[0].clone()],
            _ => vec![],
        }
        .try_into()?;
        input.key_reveals = reveals.try_into()?;
        changed.original_input = input.as_ssz_bytes().try_into()?;
        changed.body.evidence = DecisionEvidence::Fault(KeyRevealFaultLocator {
            index,
            stage: stage as u8,
        });
        assert_eq!(apply(&changed)?.root.0, r.header.consensus_root, "{name}");
    }

    // Isolate the native checks to pin the precedence of reveal faults over a mismatching quote.
    input.bid_gwei = r.winner.bid.amount + 1;
    changed.key_reveal_witnesses = r.key_reveal_witnesses.clone();
    input.key_reveals = last_invalid;
    changed.header.kind = 1;
    changed.body.predicate = 0;
    changed.body.evidence = DecisionEvidence::None([]);
    for (length, reason) in [
        (
            input.key_reveals.len(),
            "invalid candidate key reveal at index 15 stage 7",
        ),
        (input.key_reveals.len() - 1, "candidate quote differs"),
    ] {
        input.key_reveals = input.key_reveals[..length].to_vec().try_into().unwrap();
        changed.original_input = input.as_ssz_bytes().try_into().unwrap();
        assert_eq!(apply(&changed).err().unwrap().to_string(), reason);
    }
    Ok(())
}

#[test]
fn request_histories() -> Result<()> {
    use anyhow::Context;
    let dir = std::env::var_os("METIS_REQUEST_HISTORY_DIR")
        .map(std::path::PathBuf::from)
        .unwrap_or_else(|| {
            Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors/requests")
        });
    for entry in std::fs::read_dir(dir)? {
        let path = entry?.path();
        if path.extension().is_none_or(|ext| ext != "gz") {
            continue;
        }
        let output = Command::new("gzip").arg("-dc").arg(&path).output()?;
        ensure!(output.status.success(), "cannot read {}", path.display());
        let history: serde_json::Value = serde_json::from_slice(&output.stdout)?;
        let upgrades: [u64; 2] = serde_json::from_value(history["HubUpgrades"].clone())?;
        let authority: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/genesis/authority.json"))?;
        let evidence: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
        let manifest: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/genesis/manifest.json"))?;
        let mut identity: replay::GenesisIdentity = serde_json::from_value(manifest)?;
        identity.upgrades = upgrades;
        let start = metis_protocol::l1::authenticate(&authority, &evidence)?;
        let mut head = genesis_head(&history["Genesis"], start.time)?;
        let execution_genesis = history["ExecutionGenesis"].as_u64().unwrap_or(0);
        head.e = execution_genesis;
        let mut range = replay::RangeReplay::from_genesis(
            head,
            identity,
            None,
            authority,
            metis_protocol::l1::Finality::LightClient,
            &evidence,
        )?;
        let key_reveal_history = path.file_name().unwrap() == "TestInvalidKeyReveal.json.gz";
        for step in history["Steps"].as_array().context("missing steps")? {
            let raw =
                |key: &str| -> Result<Bytes> { Ok(serde_json::from_value(step[key].clone())?) };
            let record = raw("Record")?;
            let r = ReplayRecord::from_ssz_bytes(&record).unwrap();
            let witness = raw("Witness")?;
            let code = step
                .get("ReleaseCode")
                .map(|v| serde_json::from_value::<Vec<Bytes>>(v.clone()))
                .transpose()?
                .unwrap_or_default();
            let (header, requests) = if r.header.kind == 1 {
                (
                    raw("Header")?,
                    serde_json::from_value::<Option<Vec<Bytes>>>(step["Requests"].clone())?
                        .unwrap_or_default(),
                )
            } else {
                (Bytes::new(), vec![])
            };
            if key_reveal_history && r.header.height == 3 {
                assert_eq!(r.body.predicate, metis_protocol::normal::INVALID_KEY_REVEAL);
                check_key_reveal_evidence(&mut range, &record, &r, &witness)?;
                let parent = range.head().clone();
                assert_eq!(
                    range
                        .advance(&raw("WrongKeyRevealFault")?, &witness, &[], &[], &[], None)
                        .unwrap_err()
                        .to_string(),
                    "key reveal fault locator differs from the first objective fault"
                );
                assert_eq!(range.head(), &parent);
            }
            if path.file_name().unwrap() == "TestRejectedKeyRevealReplay.json.gz"
                && r.header.height == 3
            {
                assert_eq!(
                    (r.header.kind, r.body.predicate),
                    (3, metis_protocol::normal::INVALID_KEY_REVEAL)
                );
                let input = Input::from_ssz_bytes(&r.original_input).unwrap();
                assert_eq!(input.key_reveals.len(), 1);
                check_key_reveal_openings(
                    &mut range,
                    &record,
                    r.header.network_id,
                    input.key_reveals[0].sequence,
                    &witness,
                    false,
                )?;
            }
            if key_reveal_history && matches!(r.header.height, 2 | 4) {
                let parent = range.head().clone();
                let false_penalty = raw("FalseKeyRevealPenalty")?;
                let mut sections = rlp_list(&witness)?;
                let mut el = rlp_list(sections[3])?;
                el[1] = &[0xc0]; // Omit EL code, retaining the authenticated parent headers.
                el[2] = &[0xc0]; // Omit EL trie nodes.
                let parent_only = encode_raw_list(&el);
                sections[3] = &parent_only;
                assert_eq!(
                    range
                        .advance(
                            &false_penalty,
                            &encode_raw_list(&sections),
                            &[],
                            &[],
                            &[],
                            None
                        )
                        .unwrap_err()
                        .to_string(),
                    "key reveal penalty lacks an invalid reveal"
                );
                assert_eq!(range.head(), &parent);
            }
            if path.file_name().unwrap() == "TestBlockHashWitness.json.gz" && r.header.height == 4 {
                let mut sections = rlp_list(&witness)?;
                let mut el = rlp_list(sections[3])?;
                let headers = rlp_list(el[0])?;
                let missing_keys = encode_raw_list(&el[..3]);
                sections[3] = &missing_keys;
                assert_eq!(
                    range
                        .advance(
                            &record,
                            &encode_raw_list(&sections),
                            &header,
                            &requests,
                            &code,
                            None
                        )
                        .unwrap_err()
                        .to_string(),
                    "invalid geth execution witness"
                );
                let parent_only = encode_raw_list(&[headers.last().context("missing parent")?]);
                el[0] = &parent_only;
                let incomplete = encode_raw_list(&el);
                sections[3] = &incomplete;
                let error = range
                    .advance(
                        &record,
                        &encode_raw_list(&sections),
                        &header,
                        &requests,
                        &code,
                        None,
                    )
                    .unwrap_err();
                ensure!(
                    format!("{error:#}").contains("missing BLOCKHASH ancestor"),
                    "unexpected missing ancestry failure: {error:#}"
                );
            }
            if let Some(required) = step.get("RequiredNode") {
                let required: B256 = serde_json::from_value(required.clone())?;
                let mut sections = rlp_list(&witness)?;
                let mut el = rlp_list(sections[3])?;
                let nodes: Vec<Bytes> = decode_exact(el[2])?;
                let kept: Vec<_> = nodes
                    .iter()
                    .filter(|node| alloy_primitives::keccak256(node) != required)
                    .collect();
                assert_eq!(kept.len() + 1, nodes.len());
                let kept = encode(kept);
                el[2] = &kept;
                let incomplete = encode_raw_list(&el);
                sections[3] = &incomplete;
                let error = range
                    .advance(
                        &record,
                        &encode_raw_list(&sections),
                        &header,
                        &requests,
                        &code,
                        None,
                    )
                    .unwrap_err();
                assert!(
                    matches!(
                        error.downcast_ref::<eth_trie::TrieError>(),
                        Some(eth_trie::TrieError::MissingTrieNode { node_hash, .. }) if *node_hash == required
                    ),
                    "expected missing trie node {required}: {error:#}"
                );
            }
            if let Some(interval) = step.get("Interval") {
                use metis_execution_stf::{Interval, IntervalAnchor, execute};
                let interval: Interval = serde_json::from_value(interval.clone())?;
                let anchor = || IntervalAnchor {
                    pre_root: interval.public.environment.pre_root,
                    genesis_number: execution_genesis,
                    parent_hash: r.open.parent.execution_hash.into(),
                    execution_profile: r.open.execution_profile.into(),
                };
                let environment = &interval.public.environment;
                assert_eq!(
                    execute(anchor(), environment.clone(), interval.witness.clone())?,
                    interval.public
                );
                if interval.witness.headers.len() > 1 {
                    let mut incomplete = interval.witness.clone();
                    incomplete.headers.truncate(1);
                    let error = execute(anchor(), environment.clone(), incomplete).unwrap_err();
                    ensure!(
                        format!("{error:#}").contains("missing BLOCKHASH ancestor"),
                        "expected missing ancestor: {error:#}"
                    );
                }
                let mut wrong = anchor();
                wrong.parent_hash = B256::ZERO;
                assert_eq!(
                    execute(wrong, environment.clone(), interval.witness)
                        .unwrap_err()
                        .to_string(),
                    "execution parent mismatch"
                );
            }
            range
                .advance(&record, &witness, &header, &requests, &code, None)
                .with_context(|| format!("{} H{}", path.display(), r.header.height))?;
        }
    }
    Ok(())
}

#[test]
fn unsigned_state_replays_and_binds_historical_roles() -> Result<()> {
    use metis_protocol::{
        normal::ReplayInputs,
        signature_batch::{
            SignaturePublicValues, append_auth_height, initial_auth_list_commitment,
        },
    };
    use ssz::Encode;
    let output = Command::new("gzip")
        .args([
            "-dc",
            "../../spec/testvectors/requests/TestMaximumRecoveryRecords.json.gz",
        ])
        .output()?;
    ensure!(output.status.success(), "could not read recovery fixture");
    let history: serde_json::Value = serde_json::from_slice(&output.stdout)?;
    let fixture: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/signature-public-values.json"
    ))?;
    let journal = SignaturePublicValues::decode(&alloy_primitives::hex::decode(
        fixture["journal"].as_str().unwrap(),
    )?)?;
    let authority = serde_json::from_str(include_str!("../../../spec/genesis/authority.json"))?;
    let evidence = serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
    let initial = metis_protocol::l1::authenticate(&authority, &evidence)?;
    let mut identity: replay::GenesisIdentity =
        serde_json::from_str(include_str!("../../../spec/genesis/manifest.json"))?;
    identity.upgrades = serde_json::from_value(history["HubUpgrades"].clone())?;
    let mut range = replay::RangeReplay::from_genesis(
        genesis_head(&history["Genesis"], initial.time)?,
        identity,
        None,
        authority,
        metis_protocol::l1::Finality::LightClient,
        &evidence,
    )?;
    let mut auth = initial_auth_list_commitment(
        journal.network_instance_id,
        journal.source_profile_id,
        journal.start_height,
        journal.end_height,
        journal.parent_block_id,
    );
    let steps = history["Steps"].as_array().unwrap();
    for (i, step) in steps.iter().enumerate() {
        let read =
            |field: &str| -> Result<Bytes> { Ok(serde_json::from_value(step[field].clone())?) };
        let r = ReplayRecord::decode_canonical(&read("Record")?)?;
        let witness = read("Witness")?;
        let header = if r.header.kind == 1 {
            read("Header")?
        } else {
            Bytes::new()
        };
        let requests = serde_json::from_value::<Option<Vec<Bytes>>>(step["Requests"].clone())?
            .unwrap_or_default();
        if i == 0 {
            let mut wrong = r.replay_inputs();
            wrong.winner.bid.sequencer_key_id[0] ^= 1;
            let parent = range.head().clone();
            assert_eq!(
                range
                    .advance_unsigned(wrong, &witness, &header, &requests, &[], None)
                    .unwrap_err()
                    .to_string(),
                "bid KeyID differs from parent binding"
            );
            assert_eq!(range.head(), &parent);
        }
        if r.header.kind == 2 {
            let parent = range.head().clone();
            let mut too_early = r.replay_inputs();
            too_early.header.time = r.body.decision_window_start + r.open.reveal_window - 1;
            assert_eq!(
                range
                    .advance_unsigned(too_early, &witness, &header, &requests, &[], None)
                    .unwrap_err()
                    .to_string(),
                "result before authorized window"
            );
            let mut illegal_window = r.replay_inputs();
            illegal_window.body.decision_window_start = r.selection.reveal_deadline + 1;
            illegal_window.header.body_root = illegal_window.body.root();
            assert_eq!(
                range
                    .advance_unsigned(illegal_window, &witness, &header, &requests, &[], None)
                    .unwrap_err()
                    .to_string(),
                "invalid recovery window"
            );
            assert_eq!(range.head(), &parent);
        }
        let input = ReplayInputs::from_ssz_bytes(&r.replay_inputs().as_ssz_bytes()).unwrap();
        let (_, roots) = range.advance_unsigned(input, &witness, &header, &requests, &[], None)?;
        let expected: Vec<B256> = serde_json::from_value(step["AuthStatementRoots"].clone())?;
        assert!(roots.iter().copied().map(B256::from).eq(expected));
        if let Some(next) = steps.get(i + 1) {
            let next: Bytes = serde_json::from_value(next["Record"].clone())?;
            assert_eq!(
                range.head(),
                &ReplayRecord::decode_canonical(&next)?.open.parent
            );
        }
        auth = append_auth_height(auth, r.header.height, &roots)?;
    }
    assert_eq!(range.head().h, journal.end_height);
    assert_eq!(B256::from(range.head().block_id), journal.last_block_id);
    assert_eq!(auth, journal.auth_list_commitment);
    Ok(())
}

fn check_acceptance_receipt(
    fixture: &Fixture,
    name: &str,
    accepted: &serde_json::Value,
    public: &metis_da_blob::settlement::SettlementPublicValues,
) -> Result<()> {
    use alloy_sol_types::{SolEvent, SolValue};
    use metis_da_blob::settlement::RangeAccepted;
    let receipt: serde_json::Value =
        serde_json::from_slice(&fixture.read(&format!("{name}.receipt.json"))?)?;
    assert_eq!(receipt["status"], "0x1");
    for field in ["transactionHash", "blockHash"] {
        assert_eq!(receipt[field], accepted[field]);
    }
    let mut matches = 0;
    for log in receipt["logs"].as_array().unwrap() {
        let topics: Vec<B256> = serde_json::from_value(log["topics"].clone())?;
        if topics.first() != Some(&RangeAccepted::SIGNATURE_HASH) {
            continue;
        }
        let data: Bytes = serde_json::from_value(log["data"].clone())?;
        let event = RangeAccepted::decode_raw_log_validate(topics, &data)?;
        assert_eq!(
            (event.start, event.end),
            (
                public.parent.consensusHeight + 1,
                public.post.consensusHeight
            )
        );
        assert_eq!(
            (event.batch, event.accepted),
            (public.batch, public.accepted_id())
        );
        assert_eq!(event.parent.abi_encode(), public.parent.abi_encode());
        assert_eq!(event.post.abi_encode(), public.post.abi_encode());
        matches += 1;
    }
    assert_eq!(matches, 1);
    Ok(())
}

/// Recover unsigned carriers and compare them to the exact signed records from each accepted L1 range.
#[test]
fn maximum_recovery_settlement() -> Result<()> {
    use alloy_sol_types::SolValue;
    use metis_da_blob::{
        manifest::{BatchManifest, MAX_BATCH_BYTES},
        settlement::SettlementPublicValues,
    };
    use metis_protocol::{BlockIDDomain, Hash};
    use ssz::Encode;
    let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/settlement-capacity/maximum-recovery-history.tar.gz");
    let fixture = Fixture::open(
        archive,
        std::env::var_os("METIS_RECOVERY_SETTLEMENT").map(std::path::PathBuf::from),
    )?;
    let json = |path: &str| -> Result<serde_json::Value> {
        Ok(serde_json::from_slice(&fixture.read(path)?)?)
    };
    let history = json("maximum.json")?;
    let authority = json("source/authority.json")?;
    let evidence = json("source/evidence.json")?;
    let initial = metis_protocol::l1::authenticate(&authority, &evidence)?;
    let manifest = json("source/manifest.json")?;
    let profile: serde_json::Value =
        serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let domain: B256 = serde_json::from_value(profile["BlockIDDomain"].clone())?;
    let mut range = replay::RangeReplay::from_genesis(
        genesis_head(&history["Genesis"], initial.time)?,
        serde_json::from_value(manifest)?,
        None,
        authority,
        metis_protocol::l1::Finality::LightClient,
        &evidence,
    )?;
    while range.head().h < 6 {
        let final_batch = range.head().h == 5;
        let name = if final_batch {
            "maximum".to_owned()
        } else {
            format!("parent-{}", range.head().h)
        };
        let accepted = json(&format!("{name}.accepted.json"))?;
        let bytes: Bytes = serde_json::from_value(accepted["publicValues"].clone())?;
        let public = SettlementPublicValues::abi_decode_validate(&bytes)?;
        check_acceptance_receipt(&fixture, &name, &accepted, &public)?;
        let prepared = json(&format!("{name}.batch.json"))?;
        let batch: BatchManifest = serde_json::from_value(prepared["Manifest"].clone())?;
        let hashes: Vec<B256> = serde_json::from_value(prepared["BlobVersionedHashes"].clone())?;
        assert_eq!(
            range_anchor(&range).abi_encode(),
            public.parent.abi_encode()
        );
        assert_eq!(
            (batch.startHeight, batch.endHeight),
            (range.head().h + 1, public.post.consensusHeight)
        );
        assert_eq!(batch.replayCommitment, public.replay);
        ensure!(
            public.post.consensusHeight > range.head().h
                && public.post.consensusHeight <= if final_batch { 6 } else { 5 },
            "invalid recovery range"
        );
        let carriers = fixture.read(&format!("{name}.blobs"))?;
        let (blobs, tail) = carriers.as_chunks::<{ metis_da_blob::BLOB_BYTES }>();
        ensure!(tail.is_empty(), "incomplete blob");
        let openings = batch.bind_replay(
            public.batch,
            public.instance,
            BlockIDDomain(Hash(domain.0)),
            (&hashes, blobs),
            MAX_BATCH_BYTES,
            |inputs| {
                use metis_protocol::normal::ReplayRecord;
                let h = inputs.header.height;
                let step = &history["Steps"][usize::try_from(h - 1)?];
                let original: Bytes = serde_json::from_value(step["Record"].clone())?;
                let signed = ReplayRecord::decode_canonical(&original)?;
                assert_eq!(inputs.as_ssz_bytes(), signed.replay_inputs().as_ssz_bytes());
                let witness: Bytes = serde_json::from_value(step["Witness"].clone())?;
                let (header, requests): (Bytes, Vec<Bytes>) = if signed.header.kind == 1 {
                    (
                        serde_json::from_value(step["Header"].clone())?,
                        serde_json::from_value::<Option<Vec<Bytes>>>(step["Requests"].clone())?
                            .unwrap_or_default(),
                    )
                } else {
                    (Bytes::new(), vec![])
                };
                if final_batch {
                    assert_eq!((h, signed.header.kind, original.len()), (6, 3, 1_060_149));
                }
                range.advance(&original, &witness, &header, &requests, &[], None)?;
                Ok(())
            },
        )?;
        assert_eq!(openings.len(), hashes.len());
        assert_eq!(
            public.accepted_id(),
            serde_json::from_value::<B256>(accepted["acceptedID"].clone())?
        );
        assert_eq!(range_anchor(&range).abi_encode(), public.post.abi_encode());
    }
    Ok(())
}

/// Exercise the same external replay interface on every opening in the live Batch.
#[test]
fn capacity_batch() -> Result<()> {
    use alloy_sol_types::SolValue;
    use metis_da_blob::{
        manifest::{BatchManifest, ReplayAccumulator},
        settlement::SettlementPublicValues,
    };
    use metis_protocol::{BlockIDDomain, Hash};
    let work = std::env::var_os("METIS_CAPACITY_RUN").map(std::path::PathBuf::from);
    let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors/settlement-capacity/history.tar.gz");
    let history = Fixture::open(archive, work)?;
    let read = |path: &str| history.read(path);
    let json =
        |path: &str| -> Result<serde_json::Value> { Ok(serde_json::from_slice(&read(path)?)?) };
    let manifest = json("source/manifest.json")?;
    let profile: serde_json::Value =
        serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let domain: B256 = serde_json::from_value(profile["BlockIDDomain"].clone())?;
    let mut range = replay::RangeReplay::from_genesis(
        common_head(&json("gloas.inputs.json")?["Parent"])?,
        serde_json::from_value(manifest)?,
        None,
        json("source/authority.json")?,
        metis_protocol::l1::Finality::LightClient,
        &json("source/evidence.json")?,
    )?;
    for name in ["gloas", "tail"] {
        let data = json(&format!("{name}.inputs.json"))?;
        let m: BatchManifest = serde_json::from_value(data["Prepared"]["Manifest"].clone())?;
        let accepted = json(&format!("{name}.accepted.json"))?;
        let bytes: Bytes = serde_json::from_value(accepted["publicValues"].clone())?;
        let public = SettlementPublicValues::abi_decode_validate(&bytes)?;
        check_acceptance_receipt(&history, name, &accepted, &public)?;
        let mut accum = ReplayAccumulator::new(&m, BlockIDDomain(Hash(domain.0)))?;
        assert_eq!(
            range_anchor(&range).abi_encode(),
            public.parent.abi_encode()
        );
        for h in m.startHeight..=m.endHeight {
            let raw = read(&format!("history/{h}.ssz"))?;
            accum.push(&raw)?;
        }
        let replay = accum.finish()?;
        assert_eq!(
            (public.batch, public.replay, public.network, public.profile),
            (
                m.id(),
                replay,
                m.networkInstanceId,
                serde_json::from_value::<B256>(data["Target"]["Profile"].clone())?
            )
        );
        let hashes: Vec<B256> =
            serde_json::from_value(data["Prepared"]["BlobVersionedHashes"].clone())?;
        assert_eq!(
            hashes.len(),
            if name == "gloas" {
                metis_da_blob::manifest::MAX_BATCH_BYTES.div_ceil(metis_da_blob::CAPACITY)
            } else {
                1
            }
        );
        assert_eq!(m.startHeight, range.head().h + 1);
        let openings = data["Openings"].as_array().unwrap();
        assert_eq!(openings.len(), hashes.len());
        let positions = openings
            .iter()
            .map(|o| -> Result<(B256, B256)> {
                Ok((
                    serde_json::from_value(o["Z"].clone())?,
                    serde_json::from_value(o["Y"].clone())?,
                ))
            })
            .collect::<Result<Vec<_>>>()?;
        let carriers = read(&format!("{name}.blobs"))?;
        let (blobs, tail) = carriers.as_chunks::<{ metis_da_blob::BLOB_BYTES }>();
        ensure!(tail.is_empty(), "incomplete blob");
        let recovered = m.bind_replay(
            public.batch,
            public.instance,
            BlockIDDomain(Hash(domain.0)),
            (&hashes, blobs),
            metis_da_blob::manifest::MAX_BATCH_BYTES,
            |record| {
                use metis_protocol::normal::ReplayRecord;
                use ssz::Encode;
                let h = record.header.height;
                let raw = read(&format!("history/{h}.ssz"))?;
                let signed = ReplayRecord::decode_canonical(&raw)?;
                assert_eq!(record.as_ssz_bytes(), signed.replay_inputs().as_ssz_bytes());
                range
                    .advance(
                        &raw,
                        &read(&format!("history/{h}.witness.rlp"))?,
                        &read(&format!("history/{h}.header.rlp"))?,
                        &[],
                        &[],
                        None,
                    )
                    .map(|_| ())
            },
        )?;
        assert_eq!(range.head(), &common_head(&data["Post"])?);
        assert_eq!(range_anchor(&range).abi_encode(), public.post.abi_encode());
        assert_eq!(recovered, positions);
        assert_eq!(
            public.historyCheckpointID,
            serde_json::from_value::<B256>(accepted["checkpoint"].clone())?
        );
        assert_eq!(
            public.accepted_id(),
            serde_json::from_value::<B256>(accepted["acceptedID"].clone())?
        );
    }
    Ok(())
}

fn common_head(v: &serde_json::Value) -> Result<metis_protocol::normal::Head> {
    let hash =
        |key: &str| -> Result<[u8; 32]> { Ok(serde_json::from_value::<B256>(v[key].clone())?.0) };
    Ok(metis_protocol::normal::Head {
        h: v["H"].as_u64().unwrap(),
        e: v["E"].as_u64().unwrap(),
        time: v["Time"].as_u64().unwrap(),
        block_id: hash("BlockID")?,
        consensus_root: hash("ConsensusRoot")?,
        execution_hash: hash("ExecutionHash")?,
        execution_root: hash("ExecutionRoot")?,
    })
}

#[test]
fn source_normals() -> Result<()> {
    source_replay("source-history.tar.gz", None)?;
    source_replay("gloas-history.tar.gz", None)
}

#[test]
fn source_update_fees() -> Result<()> {
    let output = Command::new("gzip")
        .arg("-dc")
        .arg(
            Path::new(env!("CARGO_MANIFEST_DIR"))
                .join("../../spec/testvectors/source-update-fees.json.gz"),
        )
        .output()?;
    ensure!(output.status.success(), "could not read source fee vector");
    source_replay(
        "source-history.tar.gz",
        Some(&serde_json::from_slice(&output.stdout)?),
    )
}

fn source_replay(sample: &str, fees: Option<&serde_json::Value>) -> Result<()> {
    let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/testvectors")
        .join(sample);
    let history = Fixture::open(archive, None)?;
    let read = |entry: &str| history.read(entry);
    let json =
        |entry: &str| -> Result<serde_json::Value> { Ok(serde_json::from_slice(&read(entry)?)?) };
    let manifest = json("manifest.json")?;
    let authority = json("authority.json")?;
    let evidence = json("evidence.json")?;
    let initial = metis_protocol::l1::authenticate(&authority, &evidence)?;
    let commitments = json("commitments.json")?;
    let mut wrong = genesis_head(&commitments, initial.time)?;
    wrong.block_id[0] ^= 1;
    let rejected = replay::RangeReplay::from_genesis(
        wrong,
        serde_json::from_value(manifest.clone())?,
        None,
        authority.clone(),
        metis_protocol::l1::Finality::LightClient,
        &evidence,
    );
    assert_eq!(
        rejected
            .err()
            .expect("wrong Genesis ID accepted")
            .to_string(),
        "invalid Genesis BlockID"
    );
    let start = || {
        replay::RangeReplay::from_genesis(
            genesis_head(&commitments, initial.time)?,
            serde_json::from_value(manifest.clone())?,
            None,
            authority.clone(),
            metis_protocol::l1::Finality::LightClient,
            &evidence,
        )
    };
    let mut range = start()?;
    let mut unsigned = start()?;
    let mut vault_balance = None;
    let bytes = |v: &serde_json::Value, key: &str| -> Result<Bytes> {
        Ok(serde_json::from_value(v[key].clone())?)
    };
    let profile: serde_json::Value =
        serde_json::from_str(include_str!("../../../genesis/profile.json"))?;
    let vault: alloy_primitives::Address =
        serde_json::from_value(profile["SystemAddresses"]["L2DAFeeVault"].clone())?;
    for h in 1..=5 {
        let successor = fees.filter(|_| h == 5);
        let raw = match successor {
            Some(v) => bytes(v, "Record")?.to_vec(),
            None => read(&format!("{h}.ssz"))?,
        };
        let r = ReplayRecord::decode_canonical(&raw)?;
        let witness = match successor {
            Some(v) => bytes(v, "Witness")?.to_vec(),
            None => read(&format!("{h}.witness.rlp"))?,
        };
        let header = match (successor, r.header.kind, r.body.predicate) {
            (Some(v), 1, _) => bytes(v, "Header")?.to_vec(),
            (_, 1, _) => read(&format!("{h}.header.rlp"))?,
            (_, 3, 2) => read(&format!("{h}.candidate-header.rlp"))?,
            _ => vec![],
        };
        let source = if h <= 2 {
            Some(json(&format!("{h}.history.json"))?)
        } else {
            None
        };
        let inputs = match (fees, h) {
            (Some(v), 4 | 5) => {
                use metis_protocol::normal::ReplayInputs;
                use ssz::Encode;
                let raw = bytes(v, if h == 4 { "UpdateInputs" } else { "NextInputs" })?;
                let inputs =
                    ReplayInputs::from_ssz_bytes(&raw).expect("canonical Go DA replay inputs");
                assert_eq!(inputs.as_ssz_bytes(), raw);
                assert_eq!(r.replay_inputs().as_ssz_bytes(), raw);
                inputs
            }
            _ => r.replay_inputs(),
        };
        let public = range.advance(&raw, &witness, &header, &[], &[], source.as_ref())?;
        let (recovered, _) =
            unsigned.advance_unsigned(inputs, &witness, &header, &[], &[], source.as_ref())?;
        assert_eq!(public, recovered);
        assert_eq!(unsigned.head(), range.head());
        assert_eq!(
            public.is_some(),
            h == 1 || h == 4 || successor.is_some(),
            "unexpected execution result at {sample} H{h}"
        );

        if let (Some(v), Some(output)) = (fees, public) {
            let bal = match successor {
                Some(v) => bytes(v, "BAL")?.to_vec(),
                None => read(&format!("{h}.bal.rlp"))?,
            };
            let el: alloy_consensus::Header = decode_exact(&header)?;
            assert_eq!(
                el.block_access_list_hash,
                Some(alloy_primitives::keccak256(&bal))
            );
            let row = rlp_list(&bal)?
                .into_iter()
                .map(rlp_list)
                .collect::<Result<Vec<_>>>()?
                .into_iter()
                .find(|row| decode_exact::<alloy_primitives::Address>(row[0]).ok() == Some(vault))
                .expect("DA Vault missing from authenticated BAL");
            let changes = rlp_list(row[3])?;
            let change = rlp_list(changes[0])?;
            assert_eq!(changes.len(), 1);
            assert_eq!(decode_exact::<u64>(change[0])?, 1);
            let balance = decode_exact::<alloy_primitives::U256>(change[1])?;
            if h >= 4 {
                let (price, charge, key) = if h == 4 {
                    (224, 38_976, "UpdateHead")
                } else {
                    (5, 870, "NextHead")
                };
                assert_eq!(output.environment.da_price, price);
                assert_eq!(output.results.len(), 1);
                assert!(output.results[0].success);
                let input = Input::from_ssz_bytes(&r.original_input).expect("NORMAL candidate");
                assert_eq!(metis_da_fees::meter(&input.transactions[0])?, 174);
                use alloy_consensus::{Transaction, TxEnvelope};
                use alloy_eips::eip2718::Decodable2718;
                let tx = TxEnvelope::decode_2718_exact(&input.transactions[0])?;
                let total_fee = alloy_primitives::U256::from(output.results[0].gas_used)
                    * alloy_primitives::U256::from(
                        tx.effective_gas_price(Some(output.environment.base_fee)),
                    )
                    + alloy_primitives::U256::from(charge);
                assert_eq!(
                    total_fee,
                    serde_json::from_value::<alloy_primitives::U256>(
                        v["TotalFees"][(h - 4) as usize].clone()
                    )?
                );
                assert_eq!(
                    balance - vault_balance.unwrap(),
                    alloy_primitives::U256::from(charge)
                );
                assert_eq!(range.head(), &common_head(&v[key])?);
                assert_eq!(output.post_root.0, range.head().execution_root);
            }
            vault_balance = Some(balance);
        }
    }
    if fees.is_none() {
        assert_eq!(range.head(), &common_head(&json("head.json")?)?);
    }
    Ok(())
}

#[test]
#[ignore = "requires the two live devnet exports"]
fn isolated_networks() -> Result<()> {
    let work = std::path::PathBuf::from(std::env::var("METIS_ISOLATION_RUN")?);
    for (local, foreign) in [("a", "b"), ("b", "a")] {
        let path = work.join(local).join("export");
        let read = |name: &str| std::fs::read(path.join(name));
        let json =
            |name: &str| -> Result<serde_json::Value> { Ok(serde_json::from_slice(&read(name)?)?) };
        let authority = json("authority.json")?;
        let evidence = json("evidence.json")?;
        let initial = metis_protocol::l1::authenticate(&authority, &evidence)?;
        let mut range = replay::RangeReplay::from_genesis(
            genesis_head(&json("commitments.json")?, initial.time)?,
            serde_json::from_value(json("manifest.json")?)?,
            None,
            authority,
            metis_protocol::l1::Finality::LightClient,
            &evidence,
        )?;
        let other = work.join(foreign).join("export");
        let err = range
            .advance(
                &std::fs::read(other.join("1.ssz"))?,
                &std::fs::read(other.join("1.witness.rlp"))?,
                &[],
                &[],
                &[],
                None,
            )
            .expect_err("accepted another network's signed history");
        assert_eq!(err.to_string(), "Witness common head mismatch");
        let expected = common_head(&json("head.json")?)?;
        for h in 1..=expected.h {
            let raw = read(&format!("{h}.ssz"))?;
            let signed =
                ReplayRecord::from_ssz_bytes(&raw).map_err(|e| anyhow::anyhow!("{e:?}"))?;
            assert_eq!(signed.header.kind, 1);
            range.advance(
                &raw,
                &read(&format!("{h}.witness.rlp"))?,
                &read(&format!("{h}.header.rlp"))?,
                &[],
                &[],
                None,
            )?;
        }
        assert_eq!(range.head(), &expected);
    }
    Ok(())
}

fn genesis_head(v: &serde_json::Value, time: u64) -> Result<metis_protocol::normal::Head> {
    common_head(
        &serde_json::json!({"H":0,"E":0,"Time":time,"BlockID":v["GenesisBlockID"],"ConsensusRoot":v["ConsensusStateRoot"],
        "ExecutionHash":v["ExecutionBlockHash"],"ExecutionRoot":v["ExecutionStateRoot"]}),
    )
}

fn range_anchor(range: &replay::RangeReplay) -> metis_da_blob::settlement::StateAnchor {
    use metis_da_blob::settlement::{OutboxCheckpoint, StateAnchor};
    let h = range.head();
    let outbox = range.outbox();
    StateAnchor {
        consensusHeight: h.h,
        consensusBlockID: h.block_id.into(),
        consensusStateRoot: h.consensus_root.into(),
        executionHeight: h.e,
        executionBlockHash: h.execution_hash.into(),
        executionStateRoot: h.execution_root.into(),
        outbox: OutboxCheckpoint {
            present: outbox.is_some(),
            identity: outbox.map_or(B256::ZERO, |c| c.identity),
            root: outbox.map_or(B256::ZERO, |c| c.root),
            count: outbox.map_or(0, |c| c.count),
        },
    }
}

#[test]
#[ignore = "requires the controlled bridge archive with finalized settlement ranges"]
fn bridge_ranges() -> Result<()> {
    use alloy_primitives::{U256, keccak256};
    use alloy_sol_types::SolValue;
    use metis_da_blob::settlement::SettlementPublicValues;
    use metis_protocol::bridge::SourceDomain;
    let dir = std::path::PathBuf::from(std::env::var("METIS_BRIDGE_RUN")?);
    let json = |p: &str| -> Result<serde_json::Value> {
        Ok(serde_json::from_slice(&std::fs::read(dir.join(p))?)?)
    };
    let auth = json("source/authority.json")?;
    let proof = json("source/evidence.json")?;
    let initial = metis_protocol::l1::authenticate(&auth, &proof)?;
    let m = json("source/manifest.json")?;
    let instance = serde_json::from_value(m["Instance"].clone())?;
    let chain = m["ChainID"].as_u64().unwrap();
    let b = &m["GenericBridge"];
    let source = SourceDomain {
        sourceChainId: U256::from(chain),
        sourceNetworkInstanceId: instance,
        targetChainId: U256::from(b["L1ChainID"].as_u64().unwrap()),
        targetNetworkInstanceId: serde_json::from_value(auth["genesis"].clone())?,
        outboxInstanceId: serde_json::from_value(b["L2OutboxInstance"].clone())?,
        messageVersion: 1,
        commitmentVersion: 1,
        direction: 1,
    };
    let domain =
        keccak256((keccak256(b"METIS_SOURCE_DOMAIN_V1"), source.clone()).abi_encode_params());
    let activation = b["L2Transition"]["ActivationBlock"].as_u64().unwrap_or(0);
    let successor = if activation == 0 {
        None
    } else {
        let mut next = source;
        next.outboxInstanceId =
            serde_json::from_value(b["L2Transition"]["SuccessorInstance"].clone())?;
        Some((
            activation,
            keccak256((keccak256(b"METIS_SOURCE_DOMAIN_V1"), next).abi_encode_params()),
        ))
    };
    let schedule = replay::OutboxSchedule {
        initial: domain,
        successor,
    };
    let mut range = replay::RangeReplay::from_genesis(
        genesis_head(&json("source/commitments.json")?, initial.time)?,
        serde_json::from_value(m)?,
        Some(schedule),
        auth,
        metis_protocol::l1::Finality::LightClient,
        &proof,
    )?;
    let mut generic = vec![("fulu", None), ("enabled", Some(1)), ("gloas", Some(1))];
    if dir.join("static-history.accepted.json").is_file() {
        generic.push(("static-history", Some(2)));
    }
    let asset = [
        ("asset-bootstrap", None),
        ("asset-enabled", Some(0)),
        ("asset-minted", Some(0)),
        ("asset-return", Some(1)),
    ];
    let native = [
        ("asset-bootstrap", None),
        ("asset-enabled", Some(0)),
        ("asset-minted", Some(0)),
        ("asset-return", Some(2)),
        ("asset-refunded", Some(2)),
    ];
    let batches = if dir.join("asset-refunded.accepted.json").is_file() {
        native.as_slice()
    } else if dir.join("asset-result.json").is_file() {
        asset.as_slice()
    } else {
        generic.as_slice()
    };
    for &(name, count) in batches {
        let accepted = json(&format!("{name}.accepted.json"))?;
        let pv: Bytes = serde_json::from_value(accepted["publicValues"].clone())?;
        let public = SettlementPublicValues::abi_decode_validate(&pv)?;
        assert_eq!(
            range_anchor(&range).abi_encode(),
            public.parent.abi_encode()
        );
        for h in range.head().h + 1..=public.post.consensusHeight {
            let base = dir.join(format!("history/{h}"));
            let read = |ext: &str| std::fs::read(base.with_extension(ext));
            let history = if base.with_extension("history.json").is_file() {
                Some(serde_json::from_slice(&read("history.json")?)?)
            } else {
                None
            };
            let req: Vec<Bytes> = serde_json::from_slice(&read("requests.json")?)?;
            let raw = read("ssz")?;
            let signed = ReplayRecord::from_ssz_bytes(&raw).unwrap();
            let parent = range.outbox();
            let header = if signed.header.kind == 1 {
                read("header.rlp")?
            } else {
                ensure!(signed.header.kind == 2, "expected NO_REVEAL");
                Vec::new()
            };
            range.advance(
                &raw,
                &read("witness.rlp")?,
                &header,
                &req,
                &[],
                history.as_ref(),
            )?;
            if signed.header.kind == 2 {
                assert_eq!(range.outbox(), parent);
            }
        }
        assert_eq!(
            range.head(),
            &common_head(&json(&format!("{name}.inputs.json"))?["Post"])?
        );
        assert_eq!(range_anchor(&range).abi_encode(), public.post.abi_encode());
        assert_eq!(
            range.outbox().map(|c| (c.identity, c.count)),
            count.map(|n| (schedule.at(range.head().e), n))
        );
        assert_eq!(
            public.accepted_id(),
            serde_json::from_value::<B256>(accepted["acceptedID"].clone())?
        );
    }
    Ok(())
}

/// Record, Witness, header and History of one height.
type Inputs = (Vec<u8>, Vec<u8>, Vec<u8>, Option<serde_json::Value>);

/// Starting at a non-Genesis parent and replaying the rest of the archive
/// reaches the same head as replaying it from Genesis. The parent's L1 source
/// is opened by the next height's CL frontier, and its L1Origin record and
/// execution header by the next height's execution witness.
#[test]
fn source_resume() -> Result<()> {
    use anyhow::Context;
    use metis_protocol::l1::Finality;
    use ssz::Encode;
    // Only an archive whose height after the parent publishes a new source
    // opens the parent's source leaf in its Witness. The other archives plan
    // a successor and return to the published source without installing it,
    // so no Witness of theirs opens the leaf; a node serves the opening for
    // such a parent from its stored state.
    for (sample, last, parent) in [
        ("source-history.tar.gz", 5, 3),
        ("gloas-history.tar.gz", 5, 3),
    ] {
        let archive = Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../spec/testvectors")
            .join(sample);
        let history = Fixture::open(archive, None)?;
        let read = |entry: &str| history.read(entry);
        let json = |entry: &str| -> Result<serde_json::Value> {
            Ok(serde_json::from_slice(&read(entry)?)?)
        };
        let manifest = json("manifest.json")?;
        let authority = json("authority.json")?;
        let evidence = json("evidence.json")?;
        let initial = metis_protocol::l1::authenticate(&authority, &evidence)?;
        let commitments = json("commitments.json")?;
        let identity: replay::GenesisIdentity = serde_json::from_value(manifest.clone())?;
        let mut genesis = replay::RangeReplay::from_genesis(
            genesis_head(&commitments, initial.time)?,
            identity.clone(),
            None,
            authority.clone(),
            Finality::LightClient,
            &evidence,
        )?;
        let inputs = |h: u64| -> Result<Inputs> {
            let raw = read(&format!("{h}.ssz"))?;
            let r = ReplayRecord::from_ssz_bytes(&raw).unwrap();
            let witness = read(&format!("{h}.witness.rlp"))?;
            let header = match (r.header.kind, r.body.predicate) {
                (1, _) => read(&format!("{h}.header.rlp"))?,
                (3, 2) => read(&format!("{h}.candidate-header.rlp"))?,
                _ => vec![],
            };
            let history = read(&format!("{h}.history.json"))
                .ok()
                .map(|b| serde_json::from_slice(&b))
                .transpose()?;
            Ok((raw, witness, header, history))
        };
        // The same replay with finality left to the caller: the evidence
        // holds no bootstrap, committee update or signature.
        let bare = |e: &serde_json::Value| {
            serde_json::json!({ "light": { "version": e["light"]["version"], "data": {
                "finalized_header": e["light"]["data"]["finalized_header"],
            } }, "header": e["header"] })
        };
        let bare_history = |h: &Option<serde_json::Value>| {
            h.as_ref()
                .map(|h| serde_json::json!({ "Evidence": bare(&h["Evidence"]) }))
        };
        let mut external = replay::RangeReplay::from_genesis(
            genesis_head(&commitments, initial.time)?,
            identity.clone(),
            None,
            authority.clone(),
            Finality::External,
            &bare(&evidence),
        )?;
        assert_eq!(external.published(), &initial, "{sample}");
        let mut supplied = None;
        for h in 1..=parent {
            let (raw, witness, header, history) = inputs(h)?;
            genesis.advance(&raw, &witness, &header, &[], &[], history.as_ref())?;
            external.advance(
                &raw,
                &witness,
                &header,
                &[],
                &[],
                bare_history(&history).as_ref(),
            )?;
            assert_eq!(external.head(), genesis.head(), "{sample}: height {h}");
            assert_eq!(
                external.pending(),
                genesis.pending(),
                "{sample}: height {h}"
            );
            if history.is_some() {
                supplied = history;
            }
        }
        let parent_record = ReplayRecord::from_ssz_bytes(&read(&format!("{parent}.ssz"))?).unwrap();
        let parent_header = parent_record.header.as_ssz_bytes();
        let next = read(&format!("{}.witness.rlp", parent + 1))?;
        let sections = metis_protocol::normal::WitnessSections::decode(&next)?;
        let execution = rlp_list(sections.execution)?;
        // The execution witness of the next height carries the execution
        // header the parent names, and the state nodes its block reads.
        let execution_header = rlp_list(execution[0])?
            .into_iter()
            .find(|raw| alloy_primitives::keccak256(raw).0 == parent_record.header.execution_hash)
            .context("missing parent execution header")?;
        let nodes = rlp_list(execution[2])?
            .into_iter()
            .map(|node| {
                Ok(Bytes::from(
                    Header::decode_bytes(&mut &node[..], false)?.to_vec(),
                ))
            })
            .collect::<Result<Vec<_>>>()?;
        let from_parent = |finality,
                           header: &[u8],
                           execution_header: &[u8],
                           published: metis_protocol::l1::Anchor| {
            replay::RangeReplay::from_parent(
                identity.clone(),
                0,
                None,
                authority.clone(),
                finality,
                replay::ParentState {
                    header,
                    execution_header,
                    outbox: genesis.outbox(),
                    published,
                    source_frontier: sections.native_frontier,
                    origin_nodes: nodes.clone(),
                },
            )
        };
        let resume = |published| {
            from_parent(
                Finality::LightClient,
                &parent_header,
                execution_header,
                published,
            )
        };
        // The parent has switched source but not yet projected it: its latest
        // L1Origin record is still the Genesis source.
        let origin = replay::latest_origin(
            genesis.head().execution_root.into(),
            nodes.clone(),
            serde_json::from_str::<serde_json::Value>(include_str!(
                "../../../genesis/profile.json"
            ))?["SystemAddresses"]["L1Origin"]
                .as_str()
                .unwrap()
                .parse()?,
        )?;
        assert_ne!(genesis.published(), &initial, "{sample}");
        assert_eq!(
            origin[..4],
            [
                U256::from(initial.number),
                U256::from(initial.time),
                U256::from_be_bytes(initial.execution),
                U256::from_be_bytes(initial.state),
            ],
            "{sample}"
        );
        // A source other than the one the parent publishes is rejected.
        let mut wrong = genesis.published().clone();
        wrong.number += 1;
        assert!(resume(wrong).is_err(), "{sample}: wrong source accepted");
        // So is an execution header other than the one the parent header
        // names, and a parent header of another network.
        let other = rlp_list(execution[0])?
            .into_iter()
            .find(|raw| *raw != execution_header);
        for other in other
            .into_iter()
            .chain([&read(&format!("{parent}.ssz"))?[..]])
        {
            assert!(
                from_parent(
                    Finality::LightClient,
                    &parent_header,
                    other,
                    genesis.published().clone()
                )
                .is_err(),
                "{sample}: wrong execution header accepted"
            );
        }
        let mut foreign = parent_record.header.clone();
        foreign.network_id[0] ^= 1;
        assert!(
            from_parent(
                Finality::LightClient,
                &foreign.as_ssz_bytes(),
                execution_header,
                genesis.published().clone()
            )
            .is_err(),
            "{sample}: foreign parent header accepted"
        );
        let mut resumed = resume(genesis.published().clone())?;
        assert_eq!(resumed.head(), genesis.head());
        let mut resumed_external = from_parent(
            Finality::External,
            &parent_header,
            execution_header,
            genesis.published().clone(),
        )?;
        for h in parent + 1..=last {
            let (raw, witness, header, mut history) = inputs(h)?;
            genesis.advance(&raw, &witness, &header, &[], &[], history.as_ref())?;
            // The pending successor is not carried across the start: its History is supplied again.
            if h == parent + 1 && history.is_none() && supplied.is_some() {
                history = supplied.take();
            }
            resumed.advance(&raw, &witness, &header, &[], &[], history.as_ref())?;
            for replay in [&mut external, &mut resumed_external] {
                replay.advance(
                    &raw,
                    &witness,
                    &header,
                    &[],
                    &[],
                    bare_history(&history).as_ref(),
                )?;
                assert_eq!(replay.head(), genesis.head(), "{sample}: height {h}");
                assert_eq!(replay.outbox(), genesis.outbox(), "{sample}: height {h}");
            }
            assert_eq!(resumed.head(), genesis.head(), "{sample}: height {h}");
            assert_eq!(resumed.outbox(), genesis.outbox(), "{sample}: height {h}");
        }
        assert_eq!(resumed.published(), genesis.published(), "{sample}");
        assert_eq!(external.published(), genesis.published(), "{sample}");
        assert_eq!(
            resumed_external.published(),
            genesis.published(),
            "{sample}"
        );
    }
    Ok(())
}
