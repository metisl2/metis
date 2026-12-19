use alloy_primitives::{B256, hex, keccak256};
use anyhow::{Result, anyhow};
use metis_da_blob::{
    manifest::BatchManifest,
    settlement::{HistoryCheckpoint, HistoryRoute, SettlementPublicValues},
};
use metis_protocol::{
    ProtocolUpgrade, ProtocolVersion, Schedule,
    proof_artifact::{
        AvailabilityStatement, DATA_AVAILABILITY, HISTORY, HistoryStatement,
        PUBLIC_SIGNATURE_RANGE, SETTLEMENT_AGGREGATION, SIGNATURE_LEAF, SIGNATURE_RECURSIVE,
        SettlementStatement, SignatureStatement,
    },
    signature_batch::{SignaturePublicValues, initial_auth_list_commitment},
};
use serde_json::Value;
use ssz::{Decode, Encode};

fn decode<T: Decode + Encode>(raw: &[u8]) -> Result<T> {
    let fields = T::from_ssz_bytes(raw).map_err(|err| anyhow!("statement encoding: {err:?}"))?;
    assert_eq!(fields.as_ssz_bytes(), raw);
    Ok(fields)
}

fn commitment(kind: u8, raw: &[u8]) -> Result<B256> {
    match kind {
        SIGNATURE_LEAF | SIGNATURE_RECURSIVE => decode::<SignatureStatement>(raw)?.commitment(kind),
        DATA_AVAILABILITY => decode::<AvailabilityStatement>(raw)?.commitment(),
        HISTORY => decode::<HistoryStatement>(raw)?.commitment(),
        SETTLEMENT_AGGREGATION => decode::<SettlementStatement>(raw)?.commitment(),
        _ => anyhow::bail!("unexpected statement kind"),
    }
}

#[test]
fn shared_statement_preimages() -> Result<()> {
    let vector: Value =
        serde_json::from_str(include_str!("../../../spec/testvectors/da/statements.json"))?;
    let signature: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/signature-public-values.json"
    ))?;
    let range: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))?;
    let mut registration: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/history-checkpoint.json"
    ))?;
    let id = serde_json::from_value(
        registration
            .as_object_mut()
            .unwrap()
            .remove("CheckpointID")
            .unwrap(),
    )?;
    let history: HistoryCheckpoint = serde_json::from_value(registration)?;
    let history = history.verify(
        &HistoryRoute {
            genesis_hash: history.network,
            history_instance: history.instance,
        },
        id,
        metis_protocol::HistoryVersion::V1,
    )?;
    let bytes = |v: &Value| hex::decode(v.as_str().unwrap()).unwrap();
    let journal = SignaturePublicValues::decode(&bytes(&signature["journal"]))?;
    assert_eq!(
        journal.context_id(),
        serde_json::from_value::<B256>(vector["signatureContextID"].clone())?
    );
    let auth_in = initial_auth_list_commitment(
        journal.network_instance_id,
        journal.protocol_version,
        journal.start_height,
        journal.end_height,
        journal.parent_block_id,
    );
    let signature = SignatureStatement {
        signature_proof_version: journal.signature_proof_version,
        accumulator_in: auth_in.0,
        accumulator_out: journal.auth_list_commitment.0,
        historical_context: keccak256(b"test historical signer context").0,
    };
    assert_ne!(
        signature.commitment(SIGNATURE_LEAF)?,
        signature.commitment(SIGNATURE_RECURSIVE)?
    );
    assert!(signature.commitment(PUBLIC_SIGNATURE_RANGE).is_err());
    let manifest = BatchManifest::decode(&bytes(&range["manifest"]))?;
    let journal_bytes = bytes(&range["publicValues"]);
    let public = SettlementPublicValues::decode(&journal_bytes)?;
    let expected_artifact = &vector["settlementArtifact"];
    let mut artifact =
        decode::<metis_protocol::proof_artifact::ProofArtifact>(&bytes(&expected_artifact["ssz"]))?;
    assert_eq!(&artifact.public_values[..], journal_bytes);
    assert_eq!(&artifact.proof[..], keccak256(&journal_bytes).as_slice());
    assert_eq!(
        artifact.id()?,
        serde_json::from_value::<B256>(expected_artifact["artifactID"].clone())?
    );
    let mut old = journal_bytes;
    old.drain(96..128);
    artifact.public_values = old.try_into().unwrap();
    assert!(artifact.id().is_err());
    let manifests = std::slice::from_ref(&manifest);
    assert_eq!(public.claim(manifests)?.batches, [manifest.id()]);
    assert_eq!(manifest.replay_commitment, public.replayCommitment);
    let schedule = Schedule::new(ProtocolVersion::V1, 0, vec![])?;
    let mut wrong_config = public.proofConfigHash;
    wrong_config[0] ^= 1;
    assert!(
        public
            .statement(wrong_config, &schedule, manifests)
            .is_err()
    );
    let mut record = public.record();
    record.proofConfigHash = wrong_config;
    assert_ne!(
        record.accepted_id(public.network, public.instance),
        public.accepted_id()
    );
    let mut wrong = public.clone();
    wrong.scheduleCommitment[0] ^= 1;
    assert!(
        wrong
            .statement(public.proofConfigHash, &schedule, manifests)
            .is_err()
    );
    assert_eq!(wrong.accepted_id(), public.accepted_id());
    let boundary = Schedule::new(
        ProtocolVersion::V1,
        0,
        vec![ProtocolUpgrade {
            timestamp: manifest.end_execution_time,
            version: ProtocolVersion(2),
        }],
    )?;
    assert!(
        public
            .statement(public.proofConfigHash, &boundary, manifests)
            .is_err()
    );
    // The settlement proof binds the full journal. The AcceptedID alone
    // would miss a change to the previous anchor or the History checkpoint.
    let settlement = |p: &SettlementPublicValues| {
        p.statement(public.proofConfigHash, &schedule, manifests)?
            .commitment()
    };
    for field in ["parent", "checkpoint"] {
        let mut changed = public.clone();
        if field == "parent" {
            changed.parent.consensusStateRoot[0] ^= 1;
        } else {
            changed.historyCheckpointID[0] ^= 1;
        }
        assert_eq!(changed.accepted_id(), public.accepted_id());
        assert_ne!(settlement(&changed)?, settlement(&public)?);
    }
    let mut longer = manifest.clone();
    longer.encoded_length += 1;
    assert_ne!(
        longer.statement().commitment()?,
        manifest.statement().commitment()?
    );

    let vectors = vector["vectors"].as_array().unwrap();
    let kinds = [
        SIGNATURE_LEAF,
        SIGNATURE_RECURSIVE,
        DATA_AVAILABILITY,
        HISTORY,
        SETTLEMENT_AGGREGATION,
    ];
    assert_eq!(vectors.len(), kinds.len());
    for (item, kind) in vectors.iter().zip(kinds) {
        assert_eq!(item["kind"], kind);
        let fields = match kind {
            SIGNATURE_LEAF | SIGNATURE_RECURSIVE => signature.as_ssz_bytes(),
            DATA_AVAILABILITY => manifest.statement().as_ssz_bytes(),
            HISTORY => history
                .statement(keccak256(b"test authenticated Ethereum facts"))
                .as_ssz_bytes(),
            SETTLEMENT_AGGREGATION => public
                .statement(public.proofConfigHash, &schedule, manifests)?
                .as_ssz_bytes(),
            _ => unreachable!(),
        };
        assert_eq!(fields, bytes(&item["ssz"]));
        let expected = serde_json::from_value::<B256>(item["commitment"].clone())?;
        assert_eq!(commitment(kind, &fields)?, expected);
        let first_digest = if kind == SETTLEMENT_AGGREGATION { 0 } else { 4 };
        for offset in (first_digest..fields.len()).step_by(32) {
            let mut changed = fields.clone();
            changed[offset] ^= 1;
            assert_ne!(
                commitment(kind, &changed)?,
                expected,
                "kind {kind} offset {offset}"
            );
            changed[offset..offset + 32].fill(0);
            assert!(
                commitment(kind, &changed).is_err(),
                "kind {kind} offset {offset}"
            );
        }
        for invalid in item["invalid"].as_array().unwrap() {
            assert!(
                commitment(kind, &bytes(&invalid["ssz"])).is_err(),
                "accepted kind {kind} {}",
                invalid["reason"]
            );
        }
    }
    Ok(())
}
