//! Compare the first post-activation EL transition with a signed wallet
//! archive. The test-only V2 retains Amsterdam and changes enrollment only.
use super::*;
use crate::{Interval, IntervalAnchor, execute_interval, execute_prefix};
use metis_protocol::l1::{Authority, authenticate, decode_authority};
use metis_protocol::{
    Hash, NetworkInstanceID, ProtocolRules, ProtocolUpgrade, ProtocolVersion,
    native::NativeParent,
    normal::{ReplayIdentity, ReplayRecord},
};
use ssz::Decode;
use std::path::Path;

#[path = "../../../test-support/archive.rs"]
mod archive;

#[test]
fn first_normal_after_activation() -> Result<()> {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors/wallet-interval");
    let archive = archive::Fixture::open(path.join("history.tar.gz"), None)?;
    let record = ReplayRecord::decode_canonical(&archive.read("8.ssz")?)?;
    let parent = &record.body.context.parent;
    let instance = record.body.context.network_instance_id;
    let header: Header = decode_exact(&archive.read("8.header.rlp")?)?;
    assert_eq!(header.hash_slow().0, record.header.execution_hash);
    assert_eq!(header.timestamp, record.body.context.execution_time);
    let witness = archive.read("8.witness.rlp")?;
    let el = ParentExecution::open(
        WitnessSections::decode(&witness)?.execution,
        parent.execution_hash.into(),
        parent.e,
    )?;
    assert_eq!(el.header.state_root.0, parent.execution_root);

    // Retain the signed V1 bytes. Authenticate both historical roles using
    // their parent KeyRecords before replaying the same EL inputs under V2.
    let native = NativeParent::open(
        NetworkInstanceID(Hash(instance)),
        Hash(parent.consensus_root),
        &witness,
    )?;
    let authenticate = |validator, keys: &[metis_protocol::SigningKey]| {
        record.replay_inputs().authenticate_signed(
            parent,
            ReplayIdentity {
                schedule: metis_protocol::ReplaySchedule::client(instance.into()),
                parent_execution_time: el.header.timestamp,
            },
            validator,
            |bid| native.bidder(bid, record.body.context.open_time),
            &record.signatures(),
            keys,
        )
    };
    authenticate(native.validator(), &record.signer_keys)?;
    assert_eq!(
        authenticate(native.validator(), &record.signer_keys[..1])
            .unwrap_err()
            .to_string(),
        "incomplete raw signatures"
    );
    let mut substituted = native.validator().clone();
    substituted.algorithm = 0;
    assert_eq!(
        authenticate(&substituted, &record.signer_keys)
            .unwrap_err()
            .to_string(),
        "validator KeyID differs from parent binding"
    );

    let mut v2 = ProtocolVersion::V1.rules()?.clone();
    v2.protocol_version = ProtocolVersion(2);
    v2.enrollment_algorithms = &[];
    let schedule = Schedule::new(
        ProtocolVersion::V1,
        el.header.timestamp,
        vec![ProtocolUpgrade {
            timestamp: header.timestamp,
            version: v2.protocol_version,
        }],
    )?;
    let rules = execution_rules(&schedule, el.header.timestamp, header.timestamp, |time| {
        assert_eq!(schedule.version_at(time), v2.protocol_version);
        Ok(&v2)
    })?;
    let fork = spec_id(rules)?;
    assert_eq!(fork, evm2::SpecId::AMSTERDAM);
    let penalty = native.penalty_gwei();
    let effects = native.apply(
        &record.replay_inputs(),
        Some(&record.key_reveal_witnesses),
        &[],
        metis_protocol::addresses::L2_REQUEST_HUB.into_array(),
        None,
        None,
    )?;
    assert_eq!(effects.root.0, record.header.consensus_root);
    assert!(effects.withdrawals.is_empty());
    let mut interval: Interval =
        serde_json::from_slice(&std::fs::read(path.join("interval.json"))?)?;
    let mut db = State::open(el.header.state_root, el.nodes, el.codes)?;
    db.ancestors = el.ancestors;
    let environment = &mut interval.public.environment;
    environment.block.protocol_version = rules.protocol_version;
    let block = &environment.block;
    assert_eq!((block.slot, block.timestamp), (8, header.timestamp));
    assert_eq!(block.coinbase, header.beneficiary);
    before_origin(&mut db, &header, block, fork, penalty)?;
    // H8 inherits the projection already applied by its predecessor. No
    // Origin write or withdrawal separates the authenticated intervals.
    let start = db.materialize()?.root_hash()?;
    assert_eq!(start, environment.pre_root);
    let anchor = || IntervalAnchor {
        genesis_number: 0,
        pre_root: start,
        parent_hash: header.parent_hash,
        protocol_version: rules.protocol_version,
        network_instance_id: instance.into(),
        execution_time: header.timestamp,
    };
    let replay =
        |anchor| execute_interval(anchor, environment.clone(), interval.witness.clone(), rules);
    let mut wrong = anchor();
    wrong.pre_root = el.header.state_root;
    assert!(replay(wrong).is_err());
    let mut wrong = anchor();
    wrong.protocol_version = ProtocolVersion::V1;
    assert!(replay(wrong).is_err());
    let mut wrong = anchor();
    wrong.execution_time -= 1;
    assert!(replay(wrong).is_err());
    let tx = replay(anchor())?;
    // The RPC prefix stops after the first approval. The queue follows the
    // second, so replay both signed transactions from the same initial root.
    let input = metis_protocol::normal::Input::from_ssz_bytes(&record.original_input).unwrap();
    let transactions: Vec<_> = input
        .transactions
        .iter()
        .map(|raw| Bytes::copy_from_slice(raw))
        .collect();
    assert_eq!(transactions.len(), 2);
    assert_eq!(transactions[..1], interval.witness.transactions);
    let joined = execute_prefix(environment.clone(), &transactions, &mut db, rules)?;
    let block = block.clone();
    assert_eq!(tx, interval.public);
    let expected: crate::Public =
        serde_json::from_slice(&std::fs::read(path.join("normal-public.json"))?)?;
    assert_eq!(joined.results, expected.results);
    assert_eq!(tx.results, joined.results[..1]);
    assert_eq!(joined.post_root, expected.post_root);
    assert_eq!(joined.post_root, db.materialize()?.root_hash()?);
    let (_, _, output) = system_call(
        fork,
        &mut db,
        block.evm_block(),
        block.chain_id,
        metis_protocol::addresses::L2_REQUEST_HUB,
        Bytes::copy_from_slice(&keccak256(b"dequeue()")[..4]),
    )?;
    assert!(metis_protocol::hub::decode_prefix(&output)?.is_empty());
    credit_rewards(&mut db, header.beneficiary, effects.rewards)?;
    assert_ne!(joined.post_root, header.state_root);
    assert_eq!(db.materialize()?.root_hash()?, header.state_root);
    Ok(())
}

#[path = "../../../test-support/schedule.rs"]
mod fixture;

#[test]
fn installed_schedule_history() -> Result<()> {
    use crate::replay::{GenesisIdentity, RangeReplay};
    use fixture::{bytes, head};
    let release = fixture::load()?;
    let identity: GenesisIdentity =
        serde_json::from_str(include_str!("../../../../spec/genesis/manifest.json"))?;
    let authority = Authority::from_json(&decode_authority(include_bytes!(
        "../../../../spec/genesis/authority.json"
    ))?)?;
    let evidence = serde_json::from_str(include_str!("../../../../spec/genesis/evidence.json"))?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let parent_plan = initial.value_root(authority.as_json(), release.rules[0].auth_version.0)?;
    let before = &release.steps[0];
    let raw = bytes(&before["Record"])?;
    let genesis = ReplayRecord::decode_canonical(&raw)?
        .replay
        .body
        .context
        .parent;
    let mut replay = RangeReplay::from_genesis(genesis, identity, None, authority, &evidence)?;
    assert_eq!(identity.instance, release.instance);
    let first = replay
        .advance(
            &raw,
            &bytes(&before["Witness"])?,
            &bytes(&before["Header"])?,
            &[],
            None,
        )?
        .context("missing first NORMAL")?;
    assert_eq!(replay.head(), &head(&before["Head"])?);
    assert_eq!(first.environment.protocol_version, ProtocolVersion::V1);
    assert_eq!(before["Fork"], "Amsterdam");
    assert_eq!(
        spec_id(release.schedule.rules_at(first.environment.timestamp)?)?,
        evm2::SpecId::AMSTERDAM
    );

    let after = &release.steps[1];
    let raw = bytes(&after["Record"])?;
    let witness = bytes(&after["Witness"])?;
    let header = bytes(&after["Header"])?;
    let parent = replay.head().clone();
    // A client without this activation cannot advance, even with V2 rules.
    assert_eq!(
        replay
            .advance(&raw, &witness, &header, &[], None)
            .unwrap_err()
            .to_string(),
        "invalid execution time or protocol version"
    );
    assert_eq!(replay.head(), &parent);
    let record = ReplayRecord::decode_canonical(&raw)?;
    let h: Header = decode_exact(&header)?;
    assert_eq!(record.body.context.parent, parent);
    assert_eq!(record.body.context.publication_plan, parent_plan);
    assert_eq!(record.header.execution_time, h.timestamp);
    assert_eq!(
        h.timestamp,
        release
            .schedule
            .next_upgrade(first.environment.timestamp)
            .unwrap()
            .timestamp
    );
    assert_eq!(
        record.body.context.protocol_version,
        release.schedule.version_at(h.timestamp)
    );
    assert_eq!(
        release.schedule.rules_at(h.timestamp).is_ok(),
        cfg!(metis_test_versions)
    );
    let input = metis_protocol::normal::Input::from_ssz_bytes(&record.original_input).unwrap();
    assert!(input.key_reveals.is_empty());
    let transactions: Vec<_> = input
        .transactions
        .iter()
        .map(|raw| Bytes::copy_from_slice(raw))
        .collect();
    assert_eq!(transactions.len(), 1);
    assert_eq!(release.rules[0].da_envelope_units, 129);
    let sections = WitnessSections::decode(&witness)?;
    let el = ParentExecution::open(sections.execution, parent.execution_hash.into(), parent.e)?;
    assert_eq!(el.header.state_root.0, parent.execution_root);
    assert_eq!(el.header.timestamp, first.environment.timestamp);
    assert_eq!(after["Fork"], "Amsterdam");
    // The protocol test authenticates all four signatures and checks these
    // exact effects against the native witness. Only EL rules are injected here.
    // Admission sees the V3 announcement. The V2 Guest receives only the
    // committed V2 prefix and the date already present in the signed Open.
    let public = metis_protocol::proof_artifact::schedule_commitment(
        &release.schedule,
        record.body.context.protocol_version,
    )?;
    let prefix = release.witness_prefix(initial.time, &record)?;
    let verified = metis_protocol::ReplaySchedule::from_witness(
        release.instance,
        release.rules[0].protocol_version,
        public,
        &prefix,
    )?;
    let native = NativeParent::open_sections(verified, Hash(parent.consensus_root), sections)?;
    let result = execute_scheduled(
        Context {
            schedule: verified,
            outbox_domain: None,
            parent_hash: parent.execution_hash.into(),
            execution_hash: record.header.execution_hash.into(),
            chain_id: identity.chain_id,
            execution_genesis: 0,
            da_price: native.price(&initial),
            penalty_gwei: native.penalty_gwei(),
            projection: None,
            origin_storage_root: None,
            consumed: 0,
            rewards: release.rewards,
            identities: &[],
            withdrawals: &[],
            deposit_outcomes: &[],
            key_reveal_fees: &[],
            key_reveal_bytes: &[],
        },
        h,
        &transactions,
        el,
        |time| {
            if verified.plan().version_at(time) == ProtocolVersion::V1 {
                return ProtocolVersion::V1.rules();
            }
            ensure!(
                verified.plan().version_at(time) == release.rules[0].protocol_version,
                "unexpected activation"
            );
            assert_eq!(spec_id(&release.rules[0])?, evm2::SpecId::AMSTERDAM);
            Ok(&release.rules[0])
        },
        None,
    )?;
    assert_eq!(
        result.public.environment.protocol_version,
        ProtocolVersion(2)
    );
    assert_eq!(
        record
            .header
            .head(result.public.environment.number, result.public.post_root.0),
        head(&after["Head"])?
    );
    Ok(())
}

struct ForkRelease<'a> {
    code: &'a fixture::ForkCode,
    calls: [Option<&'static str>; 2],
}

impl PredeployUpgrades for ForkRelease<'_> {
    fn check(&self, old: &ProtocolRules, next: &ProtocolRules) -> Result<bool> {
        let index = match (old.protocol_version.0, next.protocol_version.0) {
            (1, 2) => 0,
            (2, 3) => 1,
            _ => anyhow::bail!("wrong test fork predecessor"),
        };
        ensure!(
            keccak256(&self.code.hub[index]) == next.hub_hash,
            "invalid Hub replacement"
        );
        if index == 1 {
            ensure!(
                keccak256(&self.code.escrow) == next.deposit_escrow_hash,
                "invalid deposit escrow replacement"
            );
        }
        Ok(true)
    }

    fn apply(&self, version: ProtocolVersion, state: &mut PredeployState<'_>) -> Result<()> {
        use metis_protocol::addresses::{L2_DEPOSIT_ESCROW, L2_REQUEST_HUB};
        let index = (version.0 - 2) as usize;
        // V3 reads the new Escrow interface during the Hub migration.
        if version == ProtocolVersion(3) {
            state.replace_code(L2_DEPOSIT_ESCROW, &self.code.escrow)?;
        }
        state.replace_code(L2_REQUEST_HUB, &self.code.hub[index])?;
        if let Some(call) = self.calls[index] {
            let data = Bytes::copy_from_slice(&keccak256(call)[..4]);
            let output = state.system_call(L2_REQUEST_HUB, data)?;
            ensure!(output.is_empty(), "unexpected Hub migration output");
        }
        Ok(())
    }
}

// The protocol test authenticates every native root (including both CL-only
// steps) and checks the precise effects used below, from the same Witnesses.
#[test]
fn predeploy_fork_history() -> Result<()> {
    use crate::replay::{GenesisIdentity, RangeReplay};
    use fixture::bytes;
    let (release, code) = fixture::predeploy_fork()?;
    let identity: GenesisIdentity =
        serde_json::from_str(include_str!("../../../../spec/genesis/manifest.json"))?;
    let authority = Authority::from_json(&decode_authority(include_bytes!(
        "../../../../spec/genesis/authority.json"
    ))?)?;
    let evidence = serde_json::from_str(include_str!("../../../../spec/genesis/evidence.json"))?;
    let initial = authenticate(authority.as_json(), &evidence)?;
    let first = &release.steps[0];
    let raw = bytes(&first["Record"])?;
    let genesis = ReplayRecord::decode_canonical(&raw)?
        .replay
        .body
        .context
        .parent;
    let mut replay = RangeReplay::from_genesis(genesis, identity, None, authority, &evidence)?;
    replay
        .advance(
            &raw,
            &bytes(&first["Witness"])?,
            &bytes(&first["Header"])?,
            &[bytes(&first["Requests"][0])?],
            None,
        )?
        .context("missing H1")?;
    let mut parent = replay.head().clone();
    let version = ProtocolVersion(3);
    let schedule = metis_protocol::ReplaySchedule::from_witness(
        release.instance,
        version,
        metis_protocol::proof_artifact::schedule_commitment(&release.schedule, version)?,
        &release.schedule,
    )?;
    for (i, step) in release.steps.iter().enumerate().skip(1) {
        let record = ReplayRecord::decode_canonical(&bytes(&step["Record"])?)?;
        assert_eq!(record.body.context.parent, parent);
        let h: Header = decode_exact(&bytes(&step["Header"])?)?;
        assert_eq!(h.hash_slow().0, record.header.execution_hash);
        if i < 3 {
            assert_eq!(h.hash_slow().0, parent.execution_hash);
            parent = record.header.head(h.number, h.state_root.0);
            continue;
        }
        assert_eq!(h.timestamp, record.body.context.execution_time);
        let witness = bytes(&step["Witness"])?;
        let sections = WitnessSections::decode(&witness)?;
        let execution = sections.execution;
        let native = NativeParent::open_sections(schedule, Hash(parent.consensus_root), sections)?;
        let deposits: Vec<_> = if i == 3 {
            metis_protocol::hub::decode_prefix_with(&bytes(&step["Requests"][0])?[1..], |_| {
                schedule
            })?
            .into_iter()
            .map(|r| (r, true))
            .collect()
        } else {
            vec![]
        };
        let bal = bytes(&step["AccessList"])?;
        assert_eq!(Some(keccak256(&bal)), h.block_access_list_hash);
        let run = |v1: &ProtocolRules,
                   predeploys: Option<&dyn PredeployUpgrades>|
         -> Result<ExecutedBlock> {
            let el = ParentExecution::open(execution, parent.execution_hash.into(), parent.e)?;
            assert_eq!(el.header.state_root.0, parent.execution_root);
            execute_scheduled(
                Context {
                    schedule,
                    outbox_domain: None,
                    parent_hash: parent.execution_hash.into(),
                    execution_hash: record.header.execution_hash.into(),
                    chain_id: identity.chain_id,
                    execution_genesis: 0,
                    da_price: native.price(&initial),
                    penalty_gwei: native.penalty_gwei(),
                    projection: None,
                    origin_storage_root: None,
                    consumed: 32,
                    rewards: release.rewards,
                    identities: &[],
                    withdrawals: &[],
                    deposit_outcomes: &deposits,
                    key_reveal_fees: &[],
                    key_reveal_bytes: &[],
                },
                h.clone(),
                &[],
                el,
                |time| match release.schedule.version_at(time) {
                    ProtocolVersion::V1 => Ok(v1),
                    v => release
                        .rules
                        .iter()
                        .find(|r| r.protocol_version == v)
                        .context("missing release"),
                },
                predeploys,
            )
        };
        let v1 = ProtocolVersion::V1.rules()?;
        let calls = [Some("migrateV2()"), Some("migrateV3()")];
        let fork = ForkRelease { code: &code, calls };
        if i == 3 {
            let mut wrong_parent = v1.clone();
            wrong_parent.hub_hash = B256::ZERO;
            assert_eq!(
                run(&wrong_parent, Some(&fork)).err().unwrap().to_string(),
                "unapproved Hub runtime"
            );
            assert_eq!(
                run(v1, None).err().unwrap().to_string(),
                "missing predeploy transition"
            );
            assert_eq!(
                fork.check(v1, &release.rules[1]).unwrap_err().to_string(),
                "wrong test fork predecessor"
            );
            let reject = |code: &fixture::ForkCode, calls| {
                run(v1, Some(&ForkRelease { code, calls }))
                    .err()
                    .unwrap()
                    .to_string()
            };
            let mut bad = code.clone();
            bad.escrow = Bytes::new();
            assert_eq!(reject(&bad, calls), "invalid deposit escrow replacement");
            bad = code.clone();
            bad.hub[1] = bad.hub[0].clone();
            assert_eq!(reject(&bad, calls), "invalid Hub replacement");
            // An invalid V3 runtime must fail before even a reverting V2 call.
            assert_eq!(
                reject(&bad, [calls[1], calls[1]]),
                "invalid Hub replacement"
            );
            assert_eq!(reject(&code, [calls[1], calls[1]]), "system call failed");
            assert_eq!(reject(&code, [calls[0], calls[0]]), "system call failed");
            // Identical approved runtimes alone cannot reproduce the signed root.
            assert_eq!(reject(&code, [calls[0], None]), "execution root mismatch");
        }
        let result = run(v1, Some(&fork))?;
        assert_eq!(result.public.post_root, h.state_root);
        parent = record.header.head(h.number, h.state_root.0);
    }
    assert_eq!((parent.h, parent.e), (5, 3));
    Ok(())
}
