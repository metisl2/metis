//! Test-only release scoped to this worker. Production binaries have no V2
//! registration and no externally writable rule or schedule provider.
use super::*;
use crate::{
    Hash, ReplaySchedule, SignaturePolicy,
    native::{NativeParent, RolePayments},
    normal::{Head, ReplayIdentity, ReplayRecord, WitnessSections},
};
use alloy_consensus::Header;
use alloy_rlp::decode_exact;
use std::cell::Cell;
use tree_hash::TreeHash;

#[path = "../../../test-support/schedule.rs"]
mod fixture;
use fixture::{bytes, head};

thread_local! {
    pub(super) static ACTIVE: Cell<Option<&'static fixture::Release>> = const { Cell::new(None) };
}

fn check_release_removed(release: &fixture::Release) {
    // Synthetic rules can remain available without a network activation.
    assert_eq!(
        Schedule::for_instance(release.instance).version_at(u64::MAX),
        ProtocolVersion::V1
    );
    for rule in &release.rules {
        assert_eq!(
            rule.protocol_version.rules().is_ok(),
            cfg!(metis_test_versions)
        );
    }
}

#[test]
fn installed_schedule_history() -> Result<()> {
    static RELEASE: LazyLock<fixture::Release> = LazyLock::new(|| fixture::load().unwrap());
    let release = &*RELEASE;
    let instance = release.instance.0;
    let mut parent = ReplayRecord::decode_canonical(&bytes(&release.steps[0]["Record"])?)?
        .native()
        .body
        .context
        .parent
        .clone();
    let genesis_time = parent.time;
    let mut parent_time = genesis_time;

    for step in &release.steps {
        let mut record = ReplayRecord::decode_canonical(&bytes(&step["Record"])?)?;
        let witness = bytes(&step["Witness"])?;
        let header: Header = decode_exact(&bytes(&step["Header"])?)?;
        assert_eq!(header.hash_slow().0, record.header.execution_hash);
        assert_eq!(header.timestamp, record.body.context.execution_time);
        let sections = WitnessSections::decode(&witness)?;
        assert_eq!(decode_exact::<Head>(sections.head)?, parent);
        let version = release.schedule.version_at(header.timestamp);
        let prefix = release.witness_prefix(genesis_time, &record)?;
        let schedule = ReplaySchedule::from_witness(
            release.instance,
            version,
            crate::proof_artifact::schedule_commitment(&release.schedule, version)?,
            &prefix,
        )?;
        let native = NativeParent::open_sections(schedule, Hash(parent.consensus_root), sections)?;
        let verify = |r: &ReplayRecord, p: &Head| {
            r.authenticate_result(p, instance, parent_time, native.validator(), |bid| {
                native.bidder(bid, r.body.context.open_time)
            })
        };
        if parent.h == 1 {
            // Without the network activation, even a client that implements
            // V2 must reject the new signed record.
            assert!(verify(&record, &parent).is_err());
            assert_eq!(
                release.schedule.rules_at(header.timestamp).is_ok(),
                cfg!(metis_test_versions)
            );
            ACTIVE.set(Some(release));
        }
        assert_eq!(record.body.context.protocol_version, version);
        assert_eq!(u64::from(version.0), parent.h + 1);
        verify(&record, &parent)?;
        // Verify the guest role relation under the frozen prefix, while
        // the signed client above uses the registered release.
        record.native().authenticate_roles(
            &parent,
            ReplayIdentity {
                schedule,
                parent_execution_time: parent_time,
            },
            native.validator(),
            |bid| native.bidder(bid, record.body.context.open_time),
        )?;
        let mut corrupted = parent.clone();
        corrupted.consensus_root[0] ^= 1;
        assert_eq!(
            verify(&record, &corrupted).unwrap_err().to_string(),
            "signed parent mismatch"
        );
        let algorithm = record.signer_keys[1].algorithm;
        record.signer_keys[1].algorithm = 0;
        assert_eq!(
            verify(&record, &parent).unwrap_err().to_string(),
            "public key differs from authenticated role"
        );
        record.signer_keys[1].algorithm = algorithm;
        let policy = SignaturePolicy::signing(version)?;
        assert!(policy.allows(algorithm));
        assert_eq!(
            SignaturePolicy::enrollment(version)?.allows(algorithm),
            version == ProtocolVersion::V1
        );
        let validator = &record.signer_keys[1];
        let verify_duty = |domain: &[u8], root: [u8; 32], signature: &[u8]| {
            let digest = crate::identity::hash_root_with_domain(
                Hash(root),
                Hash(crate::payload::domain(domain)),
            );
            policy.verify(validator, &digest.0, signature)
        };
        let sig = bytes(&step["OpenSignature"])?;
        assert!(verify_duty(
            b"METIS_OPEN_SIGN",
            record
                .body
                .auction()
                .unwrap()
                .open(&record.body.context)
                .tree_hash_root()
                .0,
            &sig
        ));
        let mut altered = record.body.auction().unwrap().open(&record.body.context);
        altered.protocol_version =
            ProtocolVersion(if version == ProtocolVersion::V1 { 2 } else { 1 });
        assert!(!verify_duty(
            b"METIS_OPEN_SIGN",
            altered.tree_hash_root().0,
            &sig
        ));
        assert!(verify_duty(
            b"METIS_SELECTION_SIGN",
            record.body.auction().unwrap().selection.tree_hash_root().0,
            &bytes(&step["SelectionSignature"])?
        ));
        record.signatures[1][0] ^= 1;
        assert_eq!(
            verify(&record, &parent).unwrap_err().to_string(),
            "invalid native signature"
        );
        record.signatures[1][0] ^= 1;
        version.rules()?;
        let effects = native.apply(
            record.native(),
            Some(&record.key_reveal_witnesses),
            &[],
            crate::addresses::L2_REQUEST_HUB.into_array(),
            None,
            None,
        )?;
        assert_eq!(effects.root.0, record.header.consensus_root);
        assert_eq!(effects.rewards, release.rewards);
        assert_eq!(effects.consumed, 0);
        assert!(
            effects.withdrawals.is_empty()
                && effects.identities.is_empty()
                && effects.deposit_outcomes.is_empty()
                && effects.key_reveal_fees.is_empty()
        );
        parent = record.header.head(header.number, header.state_root.0);
        assert_eq!(parent, head(&step["Head"])?);
        parent_time = header.timestamp;
    }
    ACTIVE.set(None);
    check_release_removed(release);
    Ok(())
}

#[test]
fn predeploy_fork_history() -> Result<()> {
    static RELEASE: LazyLock<fixture::Release> =
        LazyLock::new(|| fixture::predeploy_fork().unwrap().0);
    let release = &*RELEASE;
    let mut parent = ReplayRecord::decode_canonical(&bytes(&release.steps[0]["Record"])?)?
        .native()
        .body
        .context
        .parent
        .clone();
    let genesis_time = parent.time;
    let mut el_time = genesis_time;
    ACTIVE.set(Some(release));
    for (i, step) in release.steps.iter().enumerate() {
        let record = ReplayRecord::decode_canonical(&bytes(&step["Record"])?)?;
        let version = ProtocolVersion([1, 2, 3, 3, 3][i]);
        assert_eq!(record.body.context.protocol_version, version);
        let header: Header = decode_exact(&bytes(&step["Header"])?)?;
        assert_eq!(header.hash_slow().0, record.header.execution_hash);
        assert_eq!(header.number, [1, 1, 1, 2, 3][i]);
        if header.number == parent.e {
            assert_eq!(header.hash_slow().0, parent.execution_hash);
        } else {
            assert_eq!(header.timestamp, record.body.context.execution_time);
        }
        let prefix = Schedule::new(
            ProtocolVersion::V1,
            genesis_time,
            release.schedule.upgrades()[..version.0 as usize - 1].to_vec(),
        )?;
        let guest = ReplaySchedule::from_witness(
            release.instance,
            version,
            crate::proof_artifact::schedule_commitment(&release.schedule, version)?,
            &prefix,
        )?;
        let witness = bytes(&step["Witness"])?;
        for signed in [true, false] {
            let schedule = if signed {
                ReplaySchedule::client(release.instance)
            } else {
                guest
            };
            let sections = WitnessSections::decode(&witness)?;
            assert_eq!(decode_exact::<Head>(sections.head)?, parent);
            let native =
                NativeParent::open_sections(schedule, Hash(parent.consensus_root), sections)?;
            let bidder =
                |bid: &crate::normal::Bid| native.bidder(bid, record.body.context.open_time);
            let input = record.native();
            if signed {
                record.authenticate_result(
                    &parent,
                    release.instance.0,
                    el_time,
                    native.validator(),
                    bidder,
                )?;
            } else {
                input.authenticate_roles(
                    &parent,
                    ReplayIdentity {
                        schedule,
                        parent_execution_time: el_time,
                    },
                    native.validator(),
                    bidder,
                )?;
            }
            let requests = if i == 0 || i == 3 {
                let raw = bytes(&step["Requests"][0])?;
                assert_eq!(raw[0], crate::hub::REQUEST_TYPE);
                crate::hub::decode_prefix_with(&raw[1..], |_| schedule)?
            } else {
                vec![]
            };
            let effects = native.apply(
                input,
                signed.then_some(&record.key_reveal_witnesses[..]),
                &requests,
                crate::addresses::L2_REQUEST_HUB.into_array(),
                None,
                None,
            )?;
            assert_eq!(effects.root.0, record.header.consensus_root);
            assert_eq!(effects.consumed, [16, 16, 16, 32, 32][i]);
            if i >= 3 {
                assert_eq!(effects.rewards, release.rewards);
                assert!(
                    effects.withdrawals.is_empty()
                        && effects.identities.is_empty()
                        && effects.key_reveal_fees.is_empty()
                );
                assert_eq!(effects.deposit_outcomes.len(), if i == 3 { 16 } else { 0 });
                for (j, (item, accepted)) in effects.deposit_outcomes.iter().enumerate() {
                    assert!(*accepted);
                    assert_eq!(
                        (
                            item.sequence,
                            item.enqueuedHeight,
                            item.enqueuedExecutionTime
                        ),
                        (17 + j as u64, 1, el_time)
                    );
                }
            }
        }
        parent = record.header.head(header.number, header.state_root.0);
        el_time = header.timestamp;
    }
    ACTIVE.set(None);
    check_release_removed(release);
    Ok(())
}
