//! The schedule is approved by a client release and selected by the dual
//! Genesis identity. It is never supplied by a replay record or a peer.
use crate::execution_config::ExecutionConfig;
use alloy_primitives::{B256, b256};
use anyhow::{Result, ensure};
use serde::{Deserialize, Serialize};
use std::{collections::BTreeMap, sync::LazyLock};

#[derive(
    Clone,
    Copy,
    Debug,
    Eq,
    PartialEq,
    Hash,
    Deserialize,
    Serialize,
    ssz_derive::Decode,
    ssz_derive::Encode,
)]
#[ssz(struct_behaviour = "transparent")]
pub struct ProtocolVersion(pub u32);

// A version is a basic SSZ uint32. Lists of versions are packed accordingly.
impl tree_hash::TreeHash for ProtocolVersion {
    fn tree_hash_type() -> tree_hash::TreeHashType {
        u32::tree_hash_type()
    }
    fn tree_hash_packed_encoding(&self) -> tree_hash::PackedEncoding {
        self.0.tree_hash_packed_encoding()
    }
    fn tree_hash_packing_factor() -> usize {
        u32::tree_hash_packing_factor()
    }
    fn tree_hash_root(&self) -> tree_hash::Hash256 {
        self.0.tree_hash_root()
    }
}

#[derive(
    Clone, Copy, Debug, Eq, PartialEq, Deserialize, ssz_derive::Decode, ssz_derive::Encode,
)]
#[ssz(struct_behaviour = "transparent")]
pub struct SignatureProofVersion(pub u32);

impl SignatureProofVersion {
    pub const V1: Self = Self(1);
}

#[derive(
    Clone, Copy, Debug, Eq, PartialEq, Deserialize, ssz_derive::Decode, ssz_derive::Encode,
)]
#[ssz(struct_behaviour = "transparent")]
pub struct DACodecVersion(pub u32);

impl DACodecVersion {
    pub const V1: Self = Self(1);
}

#[derive(
    Clone, Copy, Debug, Eq, PartialEq, Deserialize, ssz_derive::Decode, ssz_derive::Encode,
)]
#[ssz(struct_behaviour = "transparent")]
pub struct HistoryVersion(pub u32);

impl HistoryVersion {
    pub const V1: Self = Self(1);
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Deserialize)]
pub struct BridgeVersion(pub u32);

#[derive(Clone, Copy, Debug, Eq, PartialEq, Deserialize)]
pub struct TileFormatVersion(pub u32);

#[derive(Clone)]
pub struct ProtocolRules {
    pub protocol_version: ProtocolVersion,
    pub execution_config: ExecutionConfig,
    pub execution_parameters: crate::native::ExecutionParameters,
    pub auth_version: B256,
    pub hub_hash: B256,
    pub deposit_escrow_hash: B256,
    pub operations_vault_hash: B256,
    pub origin_capacity: u64,
    pub da_envelope_units: u32,
    pub signing_algorithms: &'static [u16],
    pub enrollment_algorithms: &'static [u16],
}

static V1: ProtocolRules = ProtocolRules {
    protocol_version: ProtocolVersion::V1,
    execution_config: ExecutionConfig::amsterdam(),
    execution_parameters: crate::native::ExecutionParameters {
        target_gas_limit: 60_000_000,
        max_transactions: 4096,
        max_candidate_bytes: 1 << 20,
    },
    auth_version: b256!("425abacc2f463da983b2586904df67616b80eeea8620a0f3ecdfab11e54dd47c"),
    hub_hash: b256!("3327432fd2a8b8084d415327a188766d0124bd0a396a1a92bf1afde0b10ac56e"),
    deposit_escrow_hash: b256!("08cafb19aba12a2f690aec6f45dfa7db56ae0bc481d3aa46c4eff91b719ffb2e"),
    operations_vault_hash: b256!(
        "df4e3efd386224853304afb82d5a7a7a17cf49c57c90876634a5d7ef77471473"
    ),
    origin_capacity: 16,
    da_envelope_units: 128,
    signing_algorithms: &[crate::ML_DSA_65_ALGORITHM],
    enrollment_algorithms: &[crate::ML_DSA_65_ALGORITHM],
};

impl ProtocolVersion {
    pub const V1: Self = Self(1);

    pub fn rules(self) -> Result<&'static ProtocolRules> {
        #[cfg(test)]
        if let Some(release) = activation::ACTIVE.get()
            && let Some(rules) = release.rules.iter().find(|r| r.protocol_version == self)
        {
            return Ok(rules);
        }
        match self {
            Self::V1 => Ok(&V1),
            #[cfg(metis_test_versions)]
            Self(2 | 3) => Ok(&BACKLOG_RULES[self.0 as usize - 2]),
            _ => anyhow::bail!("unsupported protocol version {}", self.0),
        }
    }
}

// The cross-crate replay test needs the same two synthetic releases as
// node.TestScheduledHubBacklog. No network activates them in the client.
#[cfg(all(metis_test_versions, not(debug_assertions)))]
compile_error!("test protocol versions require a debug build");

#[cfg(metis_test_versions)]
static BACKLOG_RULES: LazyLock<[ProtocolRules; 2]> = LazyLock::new(|| {
    let mut v2 = V1.clone();
    v2.protocol_version = ProtocolVersion(2);
    v2.enrollment_algorithms = &[];
    v2.da_envelope_units += 1;
    let mut v3 = v2.clone();
    v3.protocol_version = ProtocolVersion(3);
    v3.auth_version[0] ^= 1;
    [v2, v3]
});

#[derive(Clone, Copy, Debug, Eq, PartialEq, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct ProtocolUpgrade {
    pub timestamp: u64,
    pub version: ProtocolVersion,
}

#[derive(Debug, Eq, PartialEq)]
pub struct Schedule {
    initial: ProtocolVersion,
    upgrades: Vec<ProtocolUpgrade>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Registration {
    #[serde(rename = "NetworkInstanceID")]
    instance: B256,
    #[serde(rename = "GenesisBlockID")]
    genesis: B256,
    #[serde(rename = "Upgrades")]
    upgrades: Vec<ProtocolUpgrade>,
}

type Registrations = BTreeMap<B256, (B256, Schedule)>;

fn registrations(files: &[&str]) -> Result<Registrations> {
    let mut networks = Registrations::new();
    for file in files {
        let reg: Registration = serde_json::from_str(file)?;
        ensure!(
            reg.instance != B256::ZERO && reg.genesis != B256::ZERO,
            "incomplete network registration"
        );
        // The exact timestamp is checked by select() against the verified Genesis.
        let schedule = Schedule::new(ProtocolVersion::V1, 0, reg.upgrades)?;
        ensure!(
            networks
                .insert(reg.instance, (reg.genesis, schedule))
                .is_none(),
            "duplicate network schedule"
        );
    }
    Ok(networks)
}

static REGISTERED: LazyLock<Registrations> = LazyLock::new(|| {
    registrations(include!(concat!(env!("OUT_DIR"), "/networks.rs")))
        .expect("invalid embedded protocol schedules")
});

static INITIAL: Schedule = Schedule {
    initial: ProtocolVersion::V1,
    upgrades: Vec::new(),
};

impl Schedule {
    pub fn new(
        initial: ProtocolVersion,
        genesis_time: u64,
        upgrades: Vec<ProtocolUpgrade>,
    ) -> Result<Self> {
        // Direct jumps require explicit client support. The V1 build has none.
        Self::from_plan(initial, genesis_time, upgrades, &[])
    }

    fn from_plan(
        initial: ProtocolVersion,
        genesis_time: u64,
        upgrades: Vec<ProtocolUpgrade>,
        direct: &[(ProtocolVersion, ProtocolVersion)],
    ) -> Result<Self> {
        ensure!(initial.0 != 0, "invalid initial protocol version");
        let (mut t, mut v) = (genesis_time, initial);
        for u in &upgrades {
            ensure!(
                u.timestamp > t
                    && u.version.0 > v.0
                    && (u.version.0 - v.0 == 1 || direct.contains(&(v, u.version))),
                "invalid protocol upgrade at {}",
                u.timestamp
            );
            (t, v) = (u.timestamp, u.version);
        }
        Ok(Self { initial, upgrades })
    }

    pub fn for_genesis(
        instance: B256,
        genesis: B256,
        initial: ProtocolVersion,
        timestamp: u64,
    ) -> Result<&'static Self> {
        Self::select(&REGISTERED, instance, genesis, initial, timestamp)
    }

    fn select(
        registrations: &Registrations,
        instance: B256,
        genesis: B256,
        initial: ProtocolVersion,
        timestamp: u64,
    ) -> Result<&Self> {
        ensure!(
            instance != B256::ZERO && genesis != B256::ZERO,
            "missing network or Genesis identity"
        );
        initial.rules()?;
        let schedule = if let Some((expected, schedule)) = registrations.get(&instance) {
            ensure!(genesis == *expected, "registered genesis mismatch");
            schedule
        } else {
            &INITIAL
        };
        ensure!(
            schedule.initial == initial && schedule.version_at(timestamp) == initial,
            "inconsistent initial protocol version"
        );
        Ok(schedule)
    }

    /// The caller authenticates the instance and Genesis before applying history.
    pub fn for_instance(instance: B256) -> &'static Self {
        #[cfg(test)]
        if let Some(release) = activation::ACTIVE.get()
            && release.instance == instance
        {
            return &release.schedule;
        }
        REGISTERED.get(&instance).map_or(&INITIAL, |(_, s)| s)
    }

    fn after(&self, t: u64) -> usize {
        self.upgrades.partition_point(|u| u.timestamp <= t)
    }
    pub fn version_at(&self, t: u64) -> ProtocolVersion {
        self.after(t)
            .checked_sub(1)
            .map_or(self.initial, |i| self.upgrades[i].version)
    }
    pub fn upgrades_between(&self, a: u64, b: u64) -> Result<&[ProtocolUpgrade]> {
        ensure!(a <= b, "backwards execution time interval");
        Ok(&self.upgrades[self.after(a)..self.after(b)])
    }
    pub fn next_upgrade(&self, t: u64) -> Option<ProtocolUpgrade> {
        self.upgrades.get(self.after(t)).copied()
    }

    pub fn initial_version(&self) -> ProtocolVersion {
        self.initial
    }

    pub fn upgrades(&self) -> &[ProtocolUpgrade] {
        &self.upgrades
    }

    /// Compare approved releases. Nodes may restart after activation.
    pub fn check_extension(&self, prior: &Schedule, released_at: u64) -> Result<()> {
        ensure!(
            self.initial == prior.initial && self.upgrades.starts_with(&prior.upgrades),
            "approved protocol schedule prefix changed"
        );
        ensure!(
            self.upgrades
                .get(prior.upgrades.len())
                .is_none_or(|u| u.timestamp > released_at.saturating_add(1)),
            "protocol upgrade overlaps release or prebuild window"
        );
        Ok(())
    }

    /// Selection is defined even if this build cannot yet execute the version.
    pub fn rules_at(&self, t: u64) -> Result<&'static ProtocolRules> {
        let version = self.version_at(t);
        version.rules().map_err(|_| {
            let activation = self
                .after(t)
                .checked_sub(1)
                .map_or(0, |i| self.upgrades[i].timestamp);
            anyhow::anyhow!(
                "unsupported protocol version {} active at {}",
                version.0,
                activation
            )
        })
    }
}

#[cfg(test)]
mod activation;

#[cfg(test)]
mod tests {
    use super::*;
    use ssz::{Decode, Encode};
    use tree_hash::TreeHash;

    #[test]
    fn protocol_v1_spec() -> Result<()> {
        use crate::addresses::*;
        let spec: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/protocol/v1.json"))?;
        let v1 = ProtocolVersion::V1.rules()?;
        assert!(v1.execution_config.is_amsterdam_at_genesis());
        assert_eq!(
            spec,
            serde_json::json!({
                "ProtocolVersion": v1.protocol_version.0,
                "DAEnvelopeUnits": v1.da_envelope_units,
                "ExecutionConfig": {"GenesisFork": "amsterdam"},
                "AuthenticationVersion": v1.auth_version,
                "ExecutionParameters": {
                    "TargetGasLimit": v1.execution_parameters.target_gas_limit,
                    "MaxTransactions": v1.execution_parameters.max_transactions,
                    "MaxCandidateBytes": v1.execution_parameters.max_candidate_bytes,
                },
                "OriginCapacity": v1.origin_capacity,
                "SystemAddresses": {
                    "SystemCaller": SYSTEM_CALLER.to_checksum(None),
                    "L2ETH": L2_ETH.to_checksum(None),
                    "L1Origin": L1_ORIGIN.to_checksum(None),
                    "L2RequestHub": L2_REQUEST_HUB.to_checksum(None),
                    "L2DepositEscrow": L2_DEPOSIT_ESCROW.to_checksum(None),
                    "L2Treasury": L2_TREASURY.to_checksum(None),
                    "L2OperationsVault": L2_OPERATIONS_VAULT.to_checksum(None),
                    "L2BridgeDispatcher": L2_BRIDGE_DISPATCHER.to_checksum(None),
                    "L2Outbox": L2_OUTBOX.to_checksum(None),
                    "L2NativeReserve": L2_NATIVE_RESERVE.to_checksum(None),
                    "L2AssetMappingRegistry": L2_ASSET_MAPPING_REGISTRY.to_checksum(None),
                    "L2CallerFactory": L2_CALLER_FACTORY.to_checksum(None),
                },
                "DepositEscrowCodeHash": v1.deposit_escrow_hash,
                "OperationsVaultCodeHash": v1.operations_vault_hash,
                "HubCodeHash": v1.hub_hash,
            })
        );
        Ok(())
    }

    #[test]
    fn shared_registrations() -> Result<()> {
        #[derive(Deserialize)]
        struct Case {
            name: String,
            files: Vec<String>,
            valid: bool,
        }
        let cases: Vec<Case> = serde_json::from_str(include_str!(
            "../../../spec/testvectors/network-registrations.json"
        ))?;
        for case in cases {
            let files: Vec<_> = case.files.iter().map(String::as_str).collect();
            assert_eq!(registrations(&files).is_ok(), case.valid, "{}", case.name);
        }
        Ok(())
    }

    #[test]
    fn approved_genesis_and_instance() -> Result<()> {
        let a = B256::repeat_byte(1);
        let b = B256::repeat_byte(2);
        let genesis = B256::repeat_byte(3);
        let version = ProtocolVersion::V1;
        let upgrade = ProtocolUpgrade {
            timestamp: 1000,
            version: ProtocolVersion(2),
        };
        let mut entry = serde_json::json!({
            "NetworkInstanceID": a,
            "GenesisBlockID": genesis,
            "Upgrades": [{"Timestamp":1000, "Version":2}]
        });
        let file = entry.to_string();
        assert!(registrations(&[&file, &file]).is_err());
        entry["GenesisBlockID"] = serde_json::json!(B256::ZERO);
        assert!(registrations(&[&entry.to_string()]).is_err());
        let registrations = registrations(&[&file])?;
        let approved = Schedule::select(&registrations, a, genesis, version, 990)?;
        let local = Schedule::select(&registrations, b, genesis, version, 990)?;
        assert_eq!(approved.next_upgrade(990), Some(upgrade));
        assert!(local.next_upgrade(990).is_none());
        assert_eq!(local.version_at(u64::MAX), ProtocolVersion::V1);
        assert_eq!(approved.version_at(1000), ProtocolVersion(2));
        assert!(Schedule::select(&registrations, a, b, version, 990).is_err());
        assert!(Schedule::select(&registrations, a, genesis, version, 1000).is_err());
        assert!(Schedule::select(&registrations, b, genesis, ProtocolVersion(0), 990).is_err());
        assert!(Schedule::select(&registrations, b, genesis, ProtocolVersion(2), 990).is_err());
        assert_eq!(approved.rules_at(999)?.origin_capacity, 16);
        assert_eq!(
            approved.rules_at(999)?.execution_config.root(),
            local.rules_at(1000)?.execution_config.root()
        );
        Ok(())
    }

    #[test]
    fn schedule_boundaries() -> Result<()> {
        #[derive(Deserialize)]
        #[serde(rename_all = "PascalCase")]
        struct Cases {
            initial_protocol_version: ProtocolVersion,
            genesis_time: u64,
            upgrades: Vec<ProtocolUpgrade>,
            queries: Vec<Query>,
        }
        #[derive(Deserialize)]
        #[serde(rename_all = "PascalCase")]
        struct Query {
            time: u64,
            version: ProtocolVersion,
            next: u64,
        }
        let v: Cases = serde_json::from_str(include_str!(
            "../../../spec/testvectors/protocol-schedule.json"
        ))?;
        let s = Schedule::new(
            v.initial_protocol_version,
            v.genesis_time,
            v.upgrades.clone(),
        )?;
        for q in v.queries {
            assert_eq!(s.version_at(q.time), q.version);
            assert_eq!(s.next_upgrade(q.time).map_or(0, |u| u.timestamp), q.next);
            if q.version == ProtocolVersion::V1 || cfg!(metis_test_versions) {
                assert_eq!(s.rules_at(q.time)?.protocol_version, q.version);
            } else {
                assert!(s.rules_at(q.time).is_err());
            }
        }
        assert_eq!(s.upgrades_between(990, 1100)?, v.upgrades);
        assert_eq!(s.upgrades_between(1000, 1100)?, &v.upgrades[1..]);
        assert!(s.upgrades_between(1000, 1000)?.is_empty());
        assert!(s.upgrades_between(1000, 999).is_err());
        for (time, version) in [
            (1000, 3),
            (999, 3),
            (1100, 2),
            (1100, 1),
            (1100, 0),
            (1100, 4),
        ] {
            let next = ProtocolUpgrade {
                timestamp: time,
                version: ProtocolVersion(version),
            };
            assert!(Schedule::new(ProtocolVersion::V1, 990, vec![v.upgrades[0], next]).is_err());
        }
        let direct = vec![ProtocolUpgrade {
            timestamp: 1000,
            version: ProtocolVersion(3),
        }];
        let v1 = ProtocolVersion::V1;
        let v3 = ProtocolVersion(3);
        assert!(Schedule::new(v1, 990, direct.clone()).is_err());
        assert!(Schedule::from_plan(v1, 990, direct.clone(), &[(ProtocolVersion(2), v3)]).is_err());
        let jump = Schedule::from_plan(v1, 990, direct, &[(v1, v3)])?;
        assert_eq!(jump.version_at(999), v1);
        assert_eq!(jump.version_at(1000), v3);
        let last = Schedule::new(
            v1,
            0,
            vec![ProtocolUpgrade {
                timestamp: u64::MAX,
                version: ProtocolVersion(2),
            }],
        )?;
        assert_eq!(last.version_at(u64::MAX), ProtocolVersion(2));
        assert_eq!(last.next_upgrade(u64::MAX), None);

        let mut first = Schedule::new(ProtocolVersion::V1, 990, vec![v.upgrades[0]])?;
        assert!(s.check_extension(&first, 1098).is_ok());
        assert!(s.check_extension(&first, 1099).is_err());
        assert!(s.check_extension(&first, u64::MAX).is_err());
        assert!(s.check_extension(&first, 1100).is_err());
        assert!(first.check_extension(&s, 999).is_err());
        first.upgrades[0].timestamp += 1;
        assert!(s.check_extension(&first, 999).is_err());
        assert!(Schedule::new(ProtocolVersion::V1, 1000, v.upgrades).is_err());
        assert!(Schedule::new(ProtocolVersion(0), 0, vec![]).is_err());
        let version = ProtocolVersion(0x12345678);
        assert_eq!(version.as_ssz_bytes(), [0x78, 0x56, 0x34, 0x12]);
        assert_eq!(version.tree_hash_root(), version.0.tree_hash_root());
        assert!(ProtocolVersion::from_ssz_bytes(&[0; 32]).is_err());
        Ok(())
    }
}
