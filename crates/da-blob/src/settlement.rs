//! Development ABI consumed by the range verifier and by the independent Accepted record verifier.
pub mod aggregation;

use crate::manifest::{BatchManifest, range_word};
use alloy_primitives::{Address, B256, Keccak256, U256, keccak256};
use alloy_sol_types::{SolValue, sol};
use anyhow::{Result, ensure};
use metis_protocol::{
    DACodecVersion, HistoryVersion, ProtocolVersion, Schedule,
    l1::history::RegisteredCheckpoint,
    proof_artifact::{HistoryStatement, ProgramRoute, schedule_commitment},
};
use std::collections::{BTreeMap, BTreeSet};

sol! {
    #[derive(serde::Deserialize)]
    struct SettlementProgram {
        bytes32 aggregationProgramID;
        bytes32 childProgramsCommitment;
        bytes32 verificationKeyCommitment;
        bytes32 backendJournalSchema;
    }
    #[derive(Debug, PartialEq, Eq)]
    struct OutboxCheckpoint {
        bool present;
        bytes32 identity;
        bytes32 root;
        uint64 count;
    }
    #[derive(Debug, PartialEq, Eq)]
    struct StateAnchor {
        uint64 consensusHeight;
        bytes32 consensusBlockID;
        bytes32 consensusStateRoot;
        uint64 executionHeight;
        bytes32 executionBlockHash;
        bytes32 executionStateRoot;
        OutboxCheckpoint outbox;
    }
    event RangeAccepted(
        bytes32 indexed acceptedID,
        bytes32 indexed batchCommitment,
        uint64 start,
        uint64 end,
        StateAnchor parent,
        StateAnchor post,
        bytes32 proofConfigHash,
        bytes32[] batches
    );
    // IDs follow height order. The range is the same four packed BE64
    // fields as in the Manifest, across the first and last Batch.
    struct SettlementClaim {
        bytes32[] batches;
        bytes32 range;
        bytes32 replayCommitment;
        bytes32 historyCheckpointID;
        StateAnchor post;
    }
    function acceptRange(bytes32 proofConfigHash, SettlementClaim claim, bytes proof) external;
    // One 384-byte record at the terminal height. Its first word commits
    // the entire list, even when the list contains only one BatchID.
    struct AcceptedRecord {
        bytes32 batchCommitment;
        bytes32 proofConfigHash;
        StateAnchor postAnchor;
    }
    // 28 static words. P and the approved prefix occupy [64,96) and
    // [96,128). Ordered batch, replay and publication commitments occupy
    // [128,224). The ten-word anchors begin at bytes 256 and 576.
    struct SettlementPublicValues {
        bytes32 network;
        bytes32 instance;
        bytes32 proofConfigHash;
        bytes32 scheduleCommitment;
        bytes32 batchCommitment;
        bytes32 replayCommitment;
        bytes32 rangePublicationCommitment;
        bytes32 historyCheckpointID;
        StateAnchor parent;
        StateAnchor post;
    }
}

pub const MAX_SETTLEMENT_BATCHES: usize = 64;

/// The packed preimage starts with the hashed domain and a 32-byte
/// big-endian count. Every ordered BatchID contributes one complete word.
pub fn batch_commitment(ids: &[B256]) -> Result<B256> {
    ensure!(
        (1..=MAX_SETTLEMENT_BATCHES).contains(&ids.len()),
        "invalid settlement batch count"
    );
    let mut hash = Keccak256::new();
    hash.update(keccak256(b"METIS_BATCHES_V2"));
    hash.update(U256::from(ids.len()).to_be_bytes::<32>());
    let mut seen = BTreeSet::new();
    for id in ids {
        ensure!(
            *id != B256::ZERO && seen.insert(id),
            "missing or repeated settlement BatchID"
        );
        hash.update(id);
    }
    Ok(hash.finalize())
}

/// A single Batch keeps its own replay commitment. Fold subsequent values
/// from left to right using the three static ABI words below.
pub fn replay_commitment(values: &[B256]) -> Result<B256> {
    let Some((first, rest)) = values.split_first() else {
        anyhow::bail!("empty settlement replay")
    };
    let tag = keccak256(b"METIS_REPLAYS_V1");
    Ok(rest.iter().fold(*first, |previous, next| {
        keccak256((tag, previous, *next).abi_encode_params())
    }))
}

/// ABI encoding includes the offset and length of the dynamic bitmap array.
/// L1 reads the actual publication words. The Guest derives the full words
/// independently from the authenticated Manifests.
pub fn range_publication_commitment(range: B256, bitmaps: &[U256]) -> B256 {
    keccak256((keccak256(b"METIS_RANGE_PUBLICATION_V1"), range, bitmaps).abi_encode_params())
}

/// Expected range values. Each constituent Manifest still requires DA,
/// State and signature verification before its commitments are trusted.
#[derive(serde::Serialize)]
#[serde(rename_all = "camelCase")]
pub struct RangeCommitments {
    pub network: B256,
    pub batches: Vec<B256>,
    pub range: B256,
    pub batch_commitment: B256,
    pub replay_commitment: B256,
    pub range_publication_commitment: B256,
    pub blob_count: usize,
}

impl RangeCommitments {
    pub fn from_manifests(manifests: &[BatchManifest]) -> Result<Self> {
        ensure!(
            (1..=MAX_SETTLEMENT_BATCHES).contains(&manifests.len()),
            "invalid settlement batch count"
        );
        let network = manifests[0].network_instance_id;
        let mut blob_count = 0;
        for pair in manifests.windows(2) {
            let (previous, next) = (&pair[0], &pair[1]);
            ensure!(
                next.network_instance_id == network
                    && previous.end_execution_time <= next.start_execution_time
                    && previous.end_height.checked_add(1) == Some(next.start_height)
                    && previous.last_block_id == next.parent_block_id,
                "invalid settlement sequence"
            );
        }
        let mut batches = Vec::with_capacity(manifests.len());
        let mut replays = Vec::with_capacity(manifests.len());
        let mut bitmaps = Vec::with_capacity(manifests.len());
        for m in manifests {
            m.check_range()?;
            batches.push(m.id());
            replays.push(m.replay_commitment);
            let n = m.blob_count()?;
            blob_count += n;
            bitmaps.push(U256::MAX >> (U256::BITS - n));
        }
        let range = range_word(&manifests[0], &manifests[manifests.len() - 1]);
        Ok(Self {
            network,
            range,
            blob_count,
            batch_commitment: batch_commitment(&batches)?,
            replay_commitment: replay_commitment(&replays)?,
            range_publication_commitment: range_publication_commitment(range, &bitmaps),
            batches,
        })
    }
}

pub use metis_protocol::l1::history::{HistoryCheckpoint, HistoryRoute};

impl SettlementProgram {
    pub fn commitment(&self) -> Result<B256> {
        ensure!(
            ![
                self.aggregationProgramID,
                self.childProgramsCommitment,
                self.verificationKeyCommitment,
                self.backendJournalSchema
            ]
            .contains(&B256::ZERO),
            "incomplete settlement program"
        );
        Ok(keccak256(
            (keccak256(b"METIS_SETTLEMENT_PROGRAM_V1"), self.clone()).abi_encode_params(),
        ))
    }
}

/// Reusable program for one History version. Deployment approval and
/// execution time are independent of this commitment.
#[derive(Clone, serde::Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ProofConfig {
    pub history_version: HistoryVersion,
    pub settlement_program: SettlementProgram,
}
impl ProofConfig {
    /// Eight static ABI words (256 bytes). ProtocolVersion, DACodecVersion
    /// and HistoryVersion occupy [32,64), [64,96) and [160,192). Each is a
    /// big-endian uint32 with 28 leading zero bytes. Program identity is
    /// reusable across deployments and activation dates. Recomputing a
    /// (ProtocolVersion, HistoryVersion) pair does not approve its program.
    pub fn hash(&self, version: ProtocolVersion, codec: DACodecVersion) -> Result<B256> {
        ensure!(
            version.0 != 0 && self.history_version.0 != 0 && codec == DACodecVersion::V1,
            "unsupported protocol, history or DA rules"
        );
        Ok(keccak256(
            (
                keccak256(b"METIS_SETTLEMENT_PROFILE_CONFIG_V1"),
                version.0,
                codec.0,
                keccak256(b"METIS_DA_BLOB_KZG_V1"),
                keccak256(b"METIS_BLOB_ROOT_V1"),
                self.history_version.0,
                self.settlement_program.commitment()?,
                keccak256(b"METIS_SETTLEMENT_PUBLIC_VALUES_V2"),
            )
                .abi_encode_params(),
        ))
    }
}

/// Independently approved L1 deployment. The caller authenticates the
/// Settlement and Registry proxies, including runtime code and checkpointVersions[id],
/// before using their journal or Registry data.
#[derive(Clone, serde::Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SettlementRoute {
    pub address: Address,
    pub network: B256,
    pub instance: B256,
    pub registry: Address,
    pub registry_code_hash: B256,
    #[serde(flatten)]
    pub history: HistoryRoute,
}

impl SettlementRoute {
    pub fn verify_checkpoint<'a>(
        &self,
        public: &SettlementPublicValues,
        checkpoint: &'a HistoryCheckpoint,
        registered_version: HistoryVersion,
    ) -> Result<RegisteredCheckpoint<'a>> {
        ensure!(
            self.address != Address::ZERO
                && self.registry != Address::ZERO
                && ![self.registry_code_hash, self.network, self.instance].contains(&B256::ZERO)
                && public.network == self.network
                && public.instance == self.instance,
            "unexpected settlement deployment"
        );
        checkpoint.verify(
            &self.history,
            public.historyCheckpointID,
            registered_version,
        )
    }
}

/// Independent programs for the same pair may coexist. The map key is
/// the exact ProofConfigHash, including the program and verifying key.
pub struct ApprovedProgram {
    pub verifier: Address,
    pub protocol_version: ProtocolVersion,
    pub config: ProofConfig,
    pub aggregation: ProgramRoute,
    pub children: BTreeMap<u8, ProgramRoute>,
    pub enabled: bool,
}

pub struct SettlementApproval<'a> {
    pub route: &'a SettlementRoute,
    pub schedule: &'a Schedule,
    pub programs: &'a BTreeMap<B256, ApprovedProgram>,
}

/// The worker opens the checkpoint only. Its version comes independently
/// from the authenticated Registry mapping and the approved program.
#[derive(Clone, serde::Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct HistoryWitness {
    pub registry: Address,
    pub registration: HistoryCheckpoint,
}

impl SettlementApproval<'_> {
    /// Admission of a new settlement uses current approval. Historical
    /// Accepted records use their own recorded hash even after retirement.
    pub fn program(
        &self,
        public: &SettlementPublicValues,
        first: &BatchManifest,
        registered_version: HistoryVersion,
    ) -> Result<&ApprovedProgram> {
        let Some(entry) = self.programs.get(&public.proofConfigHash) else {
            anyhow::bail!("unapproved proof configuration")
        };
        ensure!(
            entry.enabled
                && entry.verifier != Address::ZERO
                && entry.protocol_version == self.schedule.version_at(first.start_execution_time)
                && entry.config.history_version == registered_version
                && entry
                    .config
                    .hash(entry.protocol_version, first.da_codec_version)?
                    == public.proofConfigHash,
            "disabled or mismatched proof configuration"
        );
        Ok(entry)
    }

    /// The caller verifies the child proof under the approved program and
    /// authenticates checkpointVersions[id] at the approved Registry.
    pub fn statement(
        &self,
        public: &SettlementPublicValues,
        manifests: &[BatchManifest],
        registered_version: HistoryVersion,
        witness: &HistoryWitness,
        required_facts: B256,
        child: &HistoryStatement,
    ) -> Result<metis_protocol::proof_artifact::SettlementStatement> {
        let Some(first) = manifests.first() else {
            anyhow::bail!("empty settlement")
        };
        self.program(public, first, registered_version)?;
        ensure!(
            witness.registry == self.route.registry,
            "unexpected HistoryRegistry proxy"
        );
        let registration =
            self.route
                .verify_checkpoint(public, &witness.registration, registered_version)?;
        ensure!(
            required_facts != B256::ZERO && registration.statement(required_facts) == *child,
            "history statement differs from checkpoint or required facts"
        );
        public.statement(public.proofConfigHash, self.schedule, manifests)
    }
}

impl SettlementPublicValues {
    pub fn decode(raw: &[u8]) -> Result<Self> {
        ensure!(
            Some(raw.len()) == <Self as alloy_sol_types::SolType>::ENCODED_SIZE,
            "invalid SettlementPublicValues length"
        );
        let values = Self::abi_decode_validate(raw)?;
        ensure!(
            values.proofConfigHash != B256::ZERO && values.scheduleCommitment != B256::ZERO,
            "missing proof configuration or schedule prefix"
        );
        Ok(values)
    }

    /// Use word four of the independently authenticated public journal as
    /// the sole authority for dates in the Guest. The selected version is
    /// fixed by the approved program. The Witness contains its exact prefix.
    pub fn witness_schedule<'a>(
        &self,
        version: ProtocolVersion,
        witness: &'a Schedule,
    ) -> Result<metis_protocol::ReplaySchedule<'a>> {
        metis_protocol::ReplaySchedule::from_witness(
            self.network,
            version,
            self.scheduleCommitment,
            witness,
        )
    }

    /// Reconstruct all three ordered commitments from the authenticated
    /// list. Only the terminal Batch can have an AcceptedRecord.
    pub fn claim(&self, manifests: &[BatchManifest]) -> Result<SettlementClaim> {
        let expected = RangeCommitments::from_manifests(manifests)?;
        let first = &manifests[0];
        let last = &manifests[manifests.len() - 1];
        ensure!(
            self.network == expected.network
                && self.parent.consensusHeight.checked_add(1) == Some(first.start_height)
                && self.parent.consensusBlockID == first.parent_block_id
                && self.post.consensusHeight == last.end_height
                && self.post.consensusBlockID == last.last_block_id
                && self.batchCommitment == expected.batch_commitment
                && self.replayCommitment == expected.replay_commitment
                && self.rangePublicationCommitment == expected.range_publication_commitment,
            "unexpected settlement endpoint or publication commitment"
        );
        Ok(SettlementClaim {
            batches: expected.batches,
            range: expected.range,
            replayCommitment: self.replayCommitment,
            historyCheckpointID: self.historyCheckpointID,
            post: self.post.clone(),
        })
    }

    /// Reconstruct the statement for an independently authenticated route.
    pub fn statement(
        &self,
        config: B256,
        schedule: &Schedule,
        manifests: &[BatchManifest],
    ) -> Result<metis_protocol::proof_artifact::SettlementStatement> {
        self.claim(manifests)?;
        let version = schedule.version_at(manifests[0].start_execution_time);
        ensure!(
            version == schedule.version_at(manifests[manifests.len() - 1].end_execution_time)
                && config != B256::ZERO
                && self.proofConfigHash == config
                && self.scheduleCommitment == schedule_commitment(schedule, version)?,
            "unexpected proof configuration, protocol boundary or schedule prefix"
        );
        Ok(metis_protocol::proof_artifact::SettlementStatement {
            proof_config_hash: config.0,
            public_values_hash: keccak256(self.abi_encode()).0,
        })
    }

    pub fn record(&self) -> AcceptedRecord {
        AcceptedRecord {
            batchCommitment: self.batchCommitment,
            proofConfigHash: self.proofConfigHash,
            postAnchor: self.post.clone(),
        }
    }

    pub fn accepted_id(&self) -> B256 {
        self.record().accepted_id(self.network, self.instance)
    }
}

impl AcceptedRecord {
    pub fn accepted_id(&self, network: B256, instance: B256) -> B256 {
        keccak256(
            (
                keccak256(b"METIS_ACCEPTED_V1"),
                network,
                instance,
                self.clone(),
            )
                .abi_encode_params(),
        )
    }
}

impl StateAnchor {
    /// Project a complete joint parent onto the public ten-word ABI.
    pub fn from_head(
        h: &metis_protocol::normal::Head,
        outbox: Option<metis_protocol::bridge::Checkpoint>,
    ) -> Self {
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
}
