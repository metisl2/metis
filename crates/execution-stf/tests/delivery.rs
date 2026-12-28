//! Open the native tasks against the same archives as the signed STF tests.
#[path = "../../test-support/archive.rs"]
mod archive;

use alloy_eips::eip7685::Requests;
use alloy_primitives::{Address, B256, Keccak256, U256, hex, keccak256};
use alloy_sol_types::SolValue;
use anyhow::{Result, anyhow};
use archive::Fixture;
use metis_da_blob::{
    BLOB_BYTES,
    manifest::BatchManifest,
    settlement::{
        ApprovedProgram, HistoryWitness, ProofConfig, SettlementApproval, SettlementPublicValues,
        SettlementRoute, StateAnchor,
        aggregation::{SettlementBatch, SettlementProofs, SettlementTask},
    },
};
use metis_protocol::{
    HistoryVersion, ProtocolVersion, Schedule, SignatureProofVersion,
    l1::history::{HistoryFact, HistoryFacts},
    normal::ReplayRecord,
    proof_artifact::{
        DATA_AVAILABILITY, HISTORY, HistoryStatement, PUBLIC_SIGNATURE_RANGE, ProgramRoute, STATE,
        StateStatement, TaskInputs, append_replay_height,
    },
    signature_batch::{SignatureBatchVerifier, SignaturePublicValues, append_auth_height},
};
use serde_json::Value;
use ssz::{Decode, Encode};
use std::{collections::BTreeMap, path::Path};

fn raw(v: &Value) -> Result<Vec<u8>> {
    Ok(hex::decode(
        v.as_str().ok_or_else(|| anyhow!("expected bytes"))?,
    )?)
}
fn ssz<T: Decode>(v: &Value) -> Result<T> {
    T::from_ssz_bytes(&raw(v)?).map_err(|e| anyhow!("invalid SSZ: {e:?}"))
}
fn task(v: &Value) -> Result<SettlementTask> {
    let kind = serde_json::from_value(v["Kind"].clone())?;
    let route = ssz(&v["Route"])?;
    let inputs: TaskInputs = ssz(&v["Inputs"])?;
    assert_eq!(
        v["ID"],
        serde_json::to_value(inputs.task_id(kind, &route)?)?
    );
    Ok(SettlementTask {
        kind,
        route,
        inputs,
    })
}

#[test]
fn archived_proof_inputs() -> Result<()> {
    for (name, archive, counts) in [
        ("maximum", "maximum-recovery-history.tar.gz", &[1usize][..]),
        ("capacity", "history.tar.gz", &[133, 1][..]),
    ] {
        let dir = Path::new("../../spec/testvectors");
        let index: Value = serde_json::from_slice(&std::fs::read(
            dir.join(format!("da/proof-inputs-{name}.json")),
        )?)?;
        assert_eq!(index["Archive"], archive);
        assert_eq!(index["Range"], name);
        let fixture = Fixture::open(dir.join("settlement-capacity").join(archive), None)?;
        let json =
            |entry: &str| -> Result<Value> { Ok(serde_json::from_slice(&fixture.read(entry)?)?) };
        let route: SettlementRoute = serde_json::from_value(json("history-route.json")?)?;
        let accepted = json(&format!("{name}.accepted.json"))?;
        let data = json(&format!("{name}.inputs.json"))?;
        let witness = HistoryWitness {
            registry: route.registry,
            registration: serde_json::from_value(accepted["historyCheckpoint"].clone())?,
        };
        assert_eq!(index["AcceptedPublicValues"], accepted["publicValues"]);
        let mut deployed = SettlementPublicValues::decode(&raw(&index["AcceptedPublicValues"])?)?;
        assert_eq!(
            index["AcceptedID"],
            serde_json::to_value(deployed.accepted_id())?
        );
        let public = SettlementPublicValues::decode(&raw(&index["NativePublicValues"])?)?;
        let config: ProofConfig = serde_json::from_str(include_str!(
            "../../../spec/testvectors/da/settlement-config.json"
        ))?;
        let version = ProtocolVersion::V1;
        let initial = metis_protocol::l1::authenticate(
            &json("source/authority.json")?,
            &json("source/evidence.json")?,
        )?;
        let plan = Schedule::new(version, initial.time, vec![])?;
        deployed.proofConfigHash = config.hash(version, metis_protocol::DACodecVersion::V1)?;
        assert_eq!(public.abi_encode(), deployed.abi_encode());
        let schedule = public.witness_schedule(version, &plan)?;
        let approved = ApprovedProgram {
            enabled: true,
            verifier: Address::repeat_byte(5),
            protocol_version: version,
            aggregation: ProgramRoute {
                program_id: config.settlement_program.aggregationProgramID.0,
                verifying_key_id: config.settlement_program.verificationKeyCommitment.0,
                format_id: config.settlement_program.backendJournalSchema.0,
            },
            children: [STATE, DATA_AVAILABILITY, PUBLIC_SIGNATURE_RANGE, HISTORY]
                .into_iter()
                .map(|k| {
                    (
                        k,
                        ProgramRoute {
                            program_id: [k; 32],
                            verifying_key_id: [10 + k; 32],
                            format_id: [20 + k; 32],
                        },
                    )
                })
                .collect(),
            config,
        };
        let programs = BTreeMap::from([(public.proofConfigHash, approved)]);
        let approval = SettlementApproval {
            route: &route,
            programs: &programs,
            schedule: &plan,
        };
        let children = index["Children"]
            .as_array()
            .unwrap()
            .iter()
            .map(task)
            .collect::<Result<Vec<_>>>()?;
        let aggregate = task(&index["Aggregate"])?;
        let history: HistoryStatement = ssz(&index["History"])?;
        let mut facts = HistoryFacts::default();
        facts.extend(serde_json::from_value::<Vec<HistoryFact>>(
            data["Facts"].clone(),
        )?)?;
        assert!(facts.iter().eq([HistoryFact::from(&initial)]));
        let records = if name == "maximum" {
            json("maximum.json")?
        } else {
            Value::Null
        };
        let packed = fixture.read(&format!("{name}.blobs"))?;
        let (blobs, tail) = packed.as_chunks::<BLOB_BYTES>();
        assert!(tail.is_empty());
        let mut batches = vec![];
        let mut start = 0;
        assert_eq!(index["Batches"].as_array().unwrap().len(), counts.len());
        assert_eq!(
            data["PublishedOpenings"].as_array().unwrap().len(),
            counts.len()
        );
        assert_eq!(children.len(), 3 * counts.len() + 1);
        for (i, &count) in counts.iter().enumerate() {
            let batch = &index["Batches"][i];
            let m = BatchManifest::decode(&raw(&batch["Manifest"])?)?;
            let id = serde_json::from_value(batch["ID"].clone())?;
            assert_eq!(batch["ID"], accepted["batches"][i]);
            assert_eq!(batch["L"], m.encoded_length);
            assert_eq!(batch["FirstBlob"], start);
            assert_eq!(
                U256::from_be_slice(&raw(&batch["Mask"])?),
                U256::MAX >> (256 - count)
            );
            let hashes: Vec<B256> =
                serde_json::from_value(data["Prepared"][i]["BlobVersionedHashes"].clone())?;
            let state: StateStatement = ssz(&batch["State"])?;
            // The signed STF checks the exact empty request list for every
            // NORMAL and the unadvanced execution anchor for the penalty.
            assert_eq!(state.requests, Requests::default().requests_hash().0);
            let post = if i + 1 == counts.len() {
                public.post.clone()
            } else {
                let next = fixture.read(&format!("history/{}.ssz", m.end_height + 1))?;
                let signed = ReplayRecord::decode_canonical(&next)?;
                StateAnchor::from_head(&signed.replay_inputs().body.context.parent, None)
            };
            assert_eq!(state.post_anchor, keccak256(post.abi_encode()).0);
            let mut auth = state.accumulator_in.into();
            let mut replay = state.replay_in.into();
            let expected = SignaturePublicValues::decode(&raw(&batch["Journal"])?)?;
            let mut signatures =
                SignatureBatchVerifier::new(expected, SignatureProofVersion::V1, schedule)?;
            let mut steps = batch["Steps"].as_array().unwrap().iter();
            // These two histories install no new keys. Check the exact
            // expansion limit against the signed projection independently.
            let mut expanded = 8;
            let statement = m.bind_replay_with(
                schedule,
                id,
                (&hashes, &blobs[start..start + count]),
                &serde_json::from_value(data["PublishedOpenings"][i].clone())?,
                serde_json::from_value(batch["R"].clone())?,
                |r| {
                    let step = steps.next().unwrap();
                    let h = r.header.height;
                    let signed = if name == "maximum" {
                        raw(&records["Steps"][usize::try_from(h - 1)?]["Record"])?
                    } else {
                        fixture.read(&format!("history/{h}.ssz"))?
                    };
                    let source = ReplayRecord::decode_canonical(&signed)?;
                    let native = source.replay_inputs().as_ssz_bytes();
                    let bytes = source.replay_inputs().public_projection()?.as_ssz_bytes();
                    assert_eq!(step["NativeBytes"], native.len());
                    if name == "maximum" {
                        assert_eq!(
                            (signed.len(), native.len(), bytes.len()),
                            (1059946, 1049380, 804)
                        );
                    }
                    assert_eq!(bytes, r.as_ssz_bytes());
                    expanded += 4 + bytes.len().max(native.len());
                    signatures.push(
                        &r,
                        &source.signer_keys.iter().collect::<Vec<_>>(),
                        &source.signatures(),
                        &source.key_reveal_witnesses,
                    )?;
                    let roots = r.public_auth_roots()?;
                    auth = append_auth_height(auth, h, &roots)?;
                    replay = append_replay_height(replay, h, &bytes)?;
                    let mut hash = Keccak256::new();
                    hash.update(keccak256(b"METIS_REPLAY_RECORD_V1"));
                    hash.update(h.to_be_bytes());
                    hash.update(u32::try_from(bytes.len())?.to_be_bytes());
                    hash.update(&bytes);
                    assert_eq!(step["Height"], h);
                    assert_eq!(step["SSZBytes"], bytes.len());
                    assert_eq!(step["RecordHash"], serde_json::to_value(hash.finalize())?);
                    assert_eq!(
                        step["BlockID"],
                        serde_json::to_value(B256::from(r.header.head(0, [0; 32]).block_id))?
                    );
                    assert_eq!(
                        step["AuthRoots"],
                        serde_json::to_value(
                            roots.into_iter().map(B256::from).collect::<Vec<_>>()
                        )?
                    );
                    assert_eq!(step["Auth"], serde_json::to_value(auth)?);
                    assert_eq!(step["Replay"], serde_json::to_value(replay)?);
                    Ok(())
                },
            )?;
            assert!(steps.next().is_none());
            assert_eq!(batch["R"], expanded);
            assert_eq!(state.records, m.replay_commitment.0);
            assert_eq!(statement.as_ssz_bytes(), raw(&batch["Availability"])?);
            assert_eq!(
                signatures.finish()?.encode().as_slice(),
                raw(&batch["Journal"])?
            );
            batches.push(SettlementBatch {
                manifest: m,
                state,
                facts: facts.clone(),
                da_schedule: schedule,
                signature_schedule: schedule,
            });
            start += count;
        }
        assert_eq!(start, blobs.len());
        approval.check_settlement(
            &aggregate,
            SettlementProofs {
                public: &public,
                registered_version: HistoryVersion::V1,
                witness: &witness,
                history: &history,
                batches: &batches,
                children: &children,
            },
        )?;
    }
    Ok(())
}
