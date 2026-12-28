use alloy_primitives::{B256, hex};
use metis_protocol::{
    Hash, HeaderRoot, SignatureProofVersion, SigningKey, derive_block_id,
    normal::ReplayRecord,
    signature_batch::{
        SignatureAggregation, SignatureBatchVerifier, SignaturePublicValues, append_auth_height,
        initial_auth_list_commitment,
    },
};
use serde_json::Value;
use tree_hash::TreeHash;

fn bytes(value: &Value) -> Vec<u8> {
    hex::decode(value.as_str().unwrap()).unwrap()
}

fn key(value: &Value) -> SigningKey {
    SigningKey {
        algorithm: value["Algorithm"].as_u64().unwrap().try_into().unwrap(),
        public_key: ssz_types::VariableList::new(bytes(&value["Key"])).unwrap(),
    }
}

#[test]
fn signature_batch_and_aggregation() {
    let vector: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/signature-public-values.json"
    ))
    .unwrap();
    let raw = bytes(&vector["journal"]);
    let expected = SignaturePublicValues::decode(&raw).unwrap();
    assert_eq!(raw.len(), 152);
    for offset in [32, 36] {
        for version in [0u32, 2, 3, 4, 1 << 24] {
            let mut changed = raw.clone();
            changed[offset..offset + 4].copy_from_slice(&version.to_be_bytes());
            let decoded = SignaturePublicValues::decode(&changed);
            // The isolated build supports V2/V3 with the V1 signature proof.
            if offset == 32 && cfg!(metis_test_versions) && matches!(version, 2 | 3) {
                assert_ne!(decoded.unwrap().context_id(), expected.context_id());
            } else {
                assert!(decoded.is_err());
            }
        }
    }
    assert_eq!(expected.encode().as_slice(), raw);
    assert_eq!(
        expected.context_id().0.as_slice(),
        bytes(&vector["contextID"])
    );
    // A different but valid journal cannot retain this range's ContextID.
    for offset in [0, 47, 55, 56, 88, 120] {
        let mut changed = raw.clone();
        changed[offset] ^= 2;
        let other = SignaturePublicValues::decode(&changed).unwrap();
        assert_ne!(
            other.context_id(),
            expected.context_id(),
            "journal offset {offset}"
        );
    }
    let mut trailing = raw.clone();
    trailing.push(0);
    assert!(SignaturePublicValues::decode(&trailing).is_err());
    assert!(SignaturePublicValues::decode(&raw[..raw.len() - 1]).is_err());
    let mut bad_range = expected;
    bad_range.start_height = bad_range.end_height + 1;
    assert!(SignaturePublicValues::decode(&bad_range.encode()).is_err());

    let history: Value = serde_json::from_slice(
        &std::fs::read("../../spec/testvectors/requests/TestMaximumRecoveryRecords.json").unwrap(),
    )
    .unwrap();
    let genesis = &history["Manifest"];
    let validator = key(&genesis["Validator"]);
    let bidders: Vec<_> = genesis["Sequencers"]
        .as_array()
        .unwrap()
        .iter()
        .map(key)
        .collect();
    let steps = history["Steps"].as_array().unwrap();
    let records: Vec<_> = steps
        .iter()
        .map(|step| ReplayRecord::decode_canonical(&bytes(&step["Record"])).unwrap())
        .collect();
    let roots: Vec<Vec<[u8; 32]>> = steps
        .iter()
        .map(|step| {
            step["AuthStatementRoots"]
                .as_array()
                .unwrap()
                .iter()
                .map(|v| bytes(v).try_into().unwrap())
                .collect()
        })
        .collect();
    let proof_version = expected.signature_proof_version;
    assert!(
        SignatureBatchVerifier::new(
            expected,
            SignatureProofVersion(0),
            metis_protocol::ReplaySchedule::client(expected.network_instance_id)
        )
        .is_err()
    );
    assert!(
        SignatureBatchVerifier::new(
            expected,
            proof_version,
            metis_protocol::ReplaySchedule::client(expected.network_instance_id)
        )
        .unwrap()
        .finish()
        .is_err()
    );

    let state: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/state-shards.json"
    ))
    .unwrap();
    let plan = metis_protocol::Schedule::new(expected.protocol_version, 0, vec![]).unwrap();
    let schedule = metis_protocol::ReplaySchedule::from_witness(
        expected.network_instance_id,
        expected.protocol_version,
        serde_json::from_value(state["schedule"].clone()).unwrap(),
        &plan,
    )
    .unwrap();
    let check_range = |start: usize, end: usize| {
        let mut range = expected;
        range.start_height = records[start].header.height;
        range.end_height = records[end - 1].header.height;
        range.parent_block_id = records[start].header.parent_id.into();
        range.last_block_id =
            derive_block_id(HeaderRoot(Hash(records[end - 1].header.tree_hash_root().0)))
                .0
                .0
                .into();
        let mut auth = initial_auth_list_commitment(
            range.network_instance_id,
            range.protocol_version,
            range.start_height,
            range.end_height,
            range.parent_block_id,
        );
        for (record, roots) in records[start..end].iter().zip(&roots[start..end]) {
            auth = append_auth_height(auth, record.header.height, roots).unwrap();
        }
        range.auth_list_commitment = auth;
        let mut verifier = SignatureBatchVerifier::new(range, proof_version, schedule).unwrap();
        for record in &records[start..end] {
            let inputs = record.replay_inputs().public_projection().unwrap();
            let reveals = record.key_reveal_witnesses.to_vec();
            let bidder = &bidders
                [usize::try_from(record.body.auction().unwrap().bid.sequencer_index).unwrap()];
            let keys = vec![bidder, &validator];
            let signatures: Vec<&[u8]> = vec![&record.signatures[0], &record.signatures[1]];

            let err = verifier
                .push(&inputs, &keys[..keys.len() - 1], &signatures, &reveals)
                .unwrap_err();
            assert_eq!(err.to_string(), "incomplete signature witness");
            let err = verifier
                .push(&inputs, &keys, &signatures[..1], &reveals)
                .unwrap_err();
            assert_eq!(err.to_string(), "incomplete signature witness");
            let extra = [signatures[0], signatures[1], signatures[1]];
            let err = verifier.push(&inputs, &keys, &extra, &reveals).unwrap_err();
            assert_eq!(err.to_string(), "incomplete signature witness");
            let mut wrong_keys = keys.clone();
            wrong_keys.swap(0, keys.len() - 1);
            let err = verifier
                .push(&inputs, &wrong_keys, &signatures, &reveals)
                .unwrap_err();
            assert_eq!(err.to_string(), "signature witness KeyID mismatch");
            let mut corrupt = signatures[0].to_vec();
            corrupt[0] ^= 1;
            let mut wrong_signatures = signatures.clone();
            wrong_signatures[0] = &corrupt;
            let err = verifier
                .push(&inputs, &keys, &wrong_signatures, &reveals)
                .unwrap_err();
            assert_eq!(err.to_string(), "invalid native signature");
            wrong_signatures = signatures.clone();
            wrong_signatures.swap(0, signatures.len() - 1);
            let err = verifier
                .push(&inputs, &keys, &wrong_signatures, &reveals)
                .unwrap_err();
            assert_eq!(err.to_string(), "invalid native signature");
            verifier
                .push(&inputs, &keys, &signatures, &reveals)
                .unwrap();
        }
        verifier.finish().unwrap()
    };

    assert_eq!(check_range(0, records.len()), expected);
    for split in [1, 3, 5] {
        let first = check_range(0, split);
        let last = check_range(split, records.len());
        let mut aggregation = SignatureAggregation::new(expected).unwrap();
        assert!(aggregation.push_child(last, &roots[split..]).is_err());
        assert!(aggregation.push_child(first, &[]).is_err());
        let mut replaced_roots = roots[..split].to_vec();
        replaced_roots[0][0][0] ^= 1;
        assert!(aggregation.push_child(first, &replaced_roots).is_err());
        aggregation.push_child(first, &roots[..split]).unwrap();
        assert!(aggregation.push_child(first, &roots[..split]).is_err());
        let mut other = last;
        other.protocol_version.0 = 2;
        assert!(aggregation.push_child(other, &roots[split..]).is_err());
        other = last;
        other.signature_proof_version.0 = 2;
        assert!(aggregation.push_child(other, &roots[split..]).is_err());
        other = last;
        other.parent_block_id[0] ^= 1;
        assert!(aggregation.push_child(other, &roots[split..]).is_err());
        aggregation.push_child(last, &roots[split..]).unwrap();
        assert_eq!(aggregation.finish().unwrap(), expected);
    }
}

#[test]
fn exact_negative_key_reveal_witness() {
    check_reveal_witness("TestInvalidKeyReveal", 3, 16, true);
}

#[test]
fn exact_positive_key_reveal_witness() {
    check_reveal_witness("TestMaximumEvidenceRecord", 2, 14, false);
}

fn check_reveal_witness(name: &str, height: usize, count: usize, negative: bool) {
    let history: Value = serde_json::from_slice(
        &std::fs::read(format!("../../spec/testvectors/requests/{name}.json")).unwrap(),
    )
    .unwrap();
    let step = &history["Steps"][height - 1];
    let record = ReplayRecord::decode_canonical(&bytes(&step["Record"])).unwrap();
    let genesis: Value =
        serde_json::from_str(include_str!("../../../spec/genesis/manifest.json")).unwrap();
    let genesis = history.get("Manifest").unwrap_or(&genesis);
    let validator = key(&genesis["Validator"]);
    let index = usize::try_from(record.body.auction().unwrap().bid.sequencer_index).unwrap();
    let winner = key(&genesis["Sequencers"][index]);
    let keys = [&winner, &validator];
    let inputs = record.replay_inputs().public_projection().unwrap();
    let reveals = record.key_reveal_witnesses.to_vec();
    assert_eq!(reveals.len(), count);
    let roots = inputs.public_auth_roots().unwrap();
    if negative {
        let expected: Vec<[u8; 32]> = step["AuthStatementRoots"]
            .as_array()
            .unwrap()
            .iter()
            .map(|v| bytes(v).try_into().unwrap())
            .collect();
        assert_eq!(roots, expected);
    }

    let height = record.header.height;
    let network = B256::from(record.body.context.network_instance_id);
    let source = record.body.context.protocol_version;
    let parent = B256::from(record.header.parent_id);
    let last = B256::from(
        derive_block_id(HeaderRoot(Hash(record.header.tree_hash_root().0)))
            .0
            .0,
    );
    let signature_version = SignatureProofVersion(1);
    let expected = SignaturePublicValues {
        network_instance_id: network,
        protocol_version: source,
        signature_proof_version: signature_version,
        start_height: height,
        end_height: height,
        parent_block_id: parent,
        last_block_id: last,
        auth_list_commitment: append_auth_height(
            initial_auth_list_commitment(network, source, height, height, parent),
            height,
            &roots,
        )
        .unwrap(),
    };
    let mut verifier = SignatureBatchVerifier::new(
        expected,
        signature_version,
        metis_protocol::ReplaySchedule::client(expected.network_instance_id),
    )
    .unwrap();
    if negative {
        let wrong_fault =
            ReplayRecord::decode_canonical(&bytes(&step["WrongKeyRevealFault"])).unwrap();
        let wrong_inputs = wrong_fault.replay_inputs().public_projection().unwrap();
        let wrong_reveals = &wrong_fault.key_reveal_witnesses[..15];
        assert_eq!(wrong_reveals.len(), 15);
        let error = verifier
            .push(
                &wrong_inputs,
                &keys,
                &[&wrong_fault.signatures[0], &wrong_fault.signatures[1]],
                wrong_reveals,
            )
            .unwrap_err();
        assert_eq!(
            error.to_string(),
            "key reveal authentication outcome mismatch"
        );
    }
    let sigs: [&[u8]; 2] = [&record.signatures[0], &record.signatures[1]];
    for incomplete in [&[][..], &reveals[..count - 1]] {
        let err = verifier
            .push(&inputs, &keys, &sigs, incomplete)
            .unwrap_err();
        assert_eq!(err.to_string(), "incomplete key reveal witness");
    }
    let mut reordered = reveals.clone();
    reordered.swap(0, 1);
    let err = verifier
        .push(&inputs, &keys, &sigs, &reordered)
        .unwrap_err();
    assert_eq!(err.to_string(), "key reveal preimage unavailable");
    let mut duplicate = reveals.clone();
    duplicate[1] = duplicate[0].clone();
    let err = verifier
        .push(&inputs, &keys, &sigs, &duplicate)
        .unwrap_err();
    assert_eq!(err.to_string(), "key reveal preimage unavailable");
    let mut unbound_proof = reveals.clone();
    unbound_proof[count - 1].proof[0] ^= 1;
    let error = verifier
        .push(&inputs, &keys, &sigs, &unbound_proof)
        .unwrap_err();
    assert_eq!(error.to_string(), "key reveal preimage unavailable");
    verifier.push(&inputs, &keys, &sigs, &reveals).unwrap();
    assert_eq!(verifier.finish().unwrap(), expected);
}

#[test]
fn shared_signature_sidecar_encoding() {
    use metis_protocol::normal::SignatureSidecar;
    use ssz::{Decode, Encode};
    let fixture: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/signature-sidecar.json"
    ))
    .unwrap();
    let raw = bytes(&fixture["ssz"]);
    let sidecar = SignatureSidecar::from_ssz_bytes(&raw).unwrap();
    assert_eq!(sidecar.signatures.len(), 2);
    assert_eq!(&sidecar.signatures[1][..], &[0xbb, 0xcc]);
    assert_eq!(sidecar.key_reveal_witnesses.len(), 1);
    assert_eq!(sidecar.key_reveal_witnesses[0].reveal.sequence, 7);
    assert_eq!(&sidecar.key_reveal_witnesses[0].proof[..], &[3]);
    assert_eq!(sidecar.as_ssz_bytes(), raw);
}

#[test]
fn shared_artifact_identity() {
    use metis_protocol::proof_artifact::ProofArtifact;
    use ssz::{Decode, Encode};
    let fixture: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/proof-artifact.json"
    ))
    .unwrap();
    let raw = bytes(&fixture["ssz"]);
    let mut artifact = ProofArtifact::from_ssz_bytes(&raw).unwrap();
    let expected = fixture["artifactID"]
        .as_str()
        .unwrap()
        .parse::<B256>()
        .unwrap();
    assert_eq!(artifact.as_ssz_bytes(), raw);
    assert_eq!(artifact.id().unwrap(), expected);
    let values: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/signature-public-values.json"
    ))
    .unwrap();
    assert_eq!(&artifact.public_values[..], bytes(&values["journal"]));
    // The route, journal and proof independently bind the delivered artifact.
    for field in ["program", "vk", "format", "journal", "proof"] {
        let mut changed = ProofArtifact::from_ssz_bytes(&raw).unwrap();
        match field {
            "program" => changed.program_id[0] ^= 1,
            "vk" => changed.verifying_key_id[0] ^= 1,
            "format" => changed.format_id[0] ^= 1,
            "journal" => changed.public_values[120] ^= 1,
            _ => changed.proof[0] ^= 1,
        }
        assert_ne!(changed.id().unwrap(), expected, "{field}");
    }
    artifact.kind = 2;
    assert!(artifact.id().is_err());
}

#[test]
fn shared_task_identity() {
    use metis_protocol::proof_artifact::{Dependency, ProgramRoute, TaskInputs};
    use ssz::{Decode, Encode};
    let f: Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/prover-task.json"
    ))
    .unwrap();
    let raw = bytes(&f["inputs"]);
    assert_eq!(&raw[64..68], &1u32.to_le_bytes());
    assert_eq!(&raw[276..280], &280u32.to_le_bytes());
    let decode = || TaskInputs::from_ssz_bytes(&raw).unwrap();
    let mut inputs = decode();
    let hash = |key: &str| f[key].as_str().unwrap().parse::<B256>().unwrap();
    let route = ProgramRoute {
        program_id: hash("program").0,
        verifying_key_id: hash("vk").0,
        format_id: hash("format").0,
    };
    let id = inputs.task_id(7, &route).unwrap();
    assert_eq!(id, hash("taskID"));
    assert_ne!(inputs.task_id(6, &route).unwrap(), id);
    for offset in [0, 32, 64] {
        let mut changed = route.as_ssz_bytes();
        changed[offset] ^= 1;
        let other = ProgramRoute::from_ssz_bytes(&changed).unwrap();
        assert_ne!(
            inputs.task_id(7, &other).unwrap(),
            id,
            "route offset {offset}"
        );
        changed[offset..offset + 32].fill(0);
        let incomplete = ProgramRoute::from_ssz_bytes(&changed).unwrap();
        assert!(inputs.task_id(7, &incomplete).is_err());
    }
    // Replace each fixed input, statement, child ID and child route with a
    // different well-formed value. Also test two distinct children in reverse.
    for offset in [
        0, 32, 68, 76, 84, 116, 148, 180, 212, 244, 280, 312, 344, 376,
    ] {
        let mut changed = raw.clone();
        changed[offset] ^= 1;
        let other = TaskInputs::from_ssz_bytes(&changed).unwrap();
        assert_ne!(
            other.task_id(7, &route).unwrap(),
            id,
            "input offset {offset}"
        );
    }
    inputs
        .dependencies
        .push(Dependency {
            task: [0x11; 32],
            route,
        })
        .unwrap();
    let both = inputs.task_id(7, &route).unwrap();
    inputs.dependencies.swap(0, 1);
    let reversed = inputs.task_id(7, &route).unwrap();
    assert_ne!(reversed, both);
    for offset in [0, 32, 64, 84, 116, 148, 180, 212, 244, 280, 312, 344, 376] {
        let mut invalid = raw.clone();
        invalid[offset..offset + if offset == 64 { 4 } else { 32 }].fill(0);
        let task = TaskInputs::from_ssz_bytes(&invalid).unwrap();
        assert!(
            task.task_id(7, &route).is_err(),
            "missing field at {offset}"
        );
    }
    for version in [2, 3, 4] {
        inputs.protocol_version = metis_protocol::ProtocolVersion(version);
        let result = inputs.task_id(7, &route);
        if cfg!(metis_test_versions) && matches!(version, 2 | 3) {
            assert_ne!(result.unwrap(), reversed);
        } else {
            assert!(result.is_err());
        }
    }
    let mut leaf = decode();
    leaf.dependencies = Default::default();
    for kind in 1..=7 {
        assert_eq!(leaf.task_id(kind, &route).is_ok(), !matches!(kind, 2 | 7));
    }
    leaf.parent_anchor = [0; 32];
    leaf.history_checkpoint = [0; 32];
    assert!(leaf.task_id(4, &route).is_err());
    assert!(leaf.task_id(5, &route).is_ok());
    assert!(leaf.task_id(6, &route).is_err());
}
