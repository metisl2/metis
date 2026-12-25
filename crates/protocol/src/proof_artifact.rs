//! Public proof delivery shared with external provers and independent verifiers.
use crate::l1::history::HistoryFacts;
use alloy_primitives::{B256, Keccak256, keccak256};
use alloy_sol_types::SolValue;
use anyhow::{Result, ensure};
use ssz::Encode;
use ssz_derive::{Decode, Encode};
use ssz_types::{
    VariableList,
    typenum::{U896, U16777216},
};

pub const SIGNATURE_RANGE_PROOF: u8 = 1;
pub const SETTLEMENT_RANGE_PROOF: u8 = 2;

#[derive(Debug, Decode, Encode)]
pub struct ProofArtifact {
    pub kind: u8,
    pub program_id: [u8; 32],
    pub verifying_key_id: [u8; 32],
    pub format_id: [u8; 32],
    pub public_values: VariableList<u8, U896>,
    pub proof: VariableList<u8, U16777216>,
}

impl ProofArtifact {
    /// Check the envelope and derive the content address. The consumer still
    /// checks the approved route, exact local journal and proof validity.
    pub fn id(&self) -> Result<B256> {
        ensure!(
            self.program_id != [0; 32]
                && self.verifying_key_id != [0; 32]
                && self.format_id != [0; 32]
                && !self.proof.is_empty(),
            "invalid proof artifact envelope"
        );
        match self.kind {
            SIGNATURE_RANGE_PROOF => {
                crate::signature_batch::SignaturePublicValues::decode(&self.public_values)?;
            }
            SETTLEMENT_RANGE_PROOF => ensure!(
                self.public_values.len() == 28 * 32,
                "incorrect settlement journal length"
            ),
            _ => anyhow::bail!("unknown proof artifact kind"),
        }
        let mut digest = Keccak256::new();
        digest.update(keccak256(b"METIS_PROOF_ARTIFACT_V1"));
        digest.update(self.as_ssz_bytes());
        Ok(digest.finalize())
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Decode, Encode)]
pub struct ProgramRoute {
    pub program_id: [u8; 32],
    pub verifying_key_id: [u8; 32],
    pub format_id: [u8; 32],
}

#[derive(Debug, Clone, Decode, Encode)]
pub struct Dependency {
    pub task: [u8; 32],
    pub route: ProgramRoute,
}

#[derive(Debug, Clone, Decode, Encode)]
pub struct TaskInputs {
    pub network: [u8; 32],
    pub settlement: [u8; 32],
    pub protocol_version: crate::ProtocolVersion,
    pub start_height: u64,
    pub end_height: u64,
    pub parent_block_id: [u8; 32],
    pub last_block_id: [u8; 32],
    pub parent_anchor: [u8; 32],
    /// BatchCommitment for History and Settlement aggregation, the
    /// individual BatchID for each State, DA and signature child.
    pub batch_ref: [u8; 32],
    pub history_checkpoint: [u8; 32],
    pub statement: [u8; 32],
    pub dependencies: VariableList<Dependency, ssz_types::typenum::U1024>,
}

pub const SIGNATURE_LEAF: u8 = 1;
pub const SIGNATURE_RECURSIVE: u8 = 2;
pub const PUBLIC_SIGNATURE_RANGE: u8 = 3;
pub const STATE: u8 = 4;
pub const DATA_AVAILABILITY: u8 = 5;
pub const HISTORY: u8 = 6;
pub const SETTLEMENT_AGGREGATION: u8 = 7;

impl TaskInputs {
    /// Commit to the supplied route, statement and ordered dependencies.
    /// Callers reconstruct those values from their approved task context.
    pub fn task_id(&self, kind: u8, route: &ProgramRoute) -> Result<B256> {
        ensure!(
            (SIGNATURE_LEAF..=SETTLEMENT_AGGREGATION).contains(&kind)
                && self.start_height > 0
                && self.end_height >= self.start_height,
            "invalid prover task kind or range"
        );
        self.protocol_version.rules()?;
        ensure!(
            [
                route.program_id,
                route.verifying_key_id,
                route.format_id,
                self.network,
                self.parent_block_id,
                self.last_block_id,
                self.statement
            ]
            .iter()
            .all(|id| *id != [0; 32]),
            "incomplete prover task identity"
        );
        if kind >= STATE {
            ensure!(
                self.batch_ref != [0; 32]
                    && self.settlement != [0; 32]
                    && (!matches!(kind, STATE | SETTLEMENT_AGGREGATION)
                        || self.parent_anchor != [0; 32])
                    && (!matches!(kind, HISTORY | SETTLEMENT_AGGREGATION)
                        || self.history_checkpoint != [0; 32]),
                "incomplete batch statement"
            );
        }
        if matches!(kind, SIGNATURE_RECURSIVE | SETTLEMENT_AGGREGATION) {
            ensure!(
                !self.dependencies.is_empty(),
                "missing child proof dependencies"
            );
        }
        ensure!(
            self.dependencies.iter().all(|child| [
                child.task,
                child.route.program_id,
                child.route.verifying_key_id,
                child.route.format_id
            ]
            .iter()
            .all(|id| *id != [0; 32])),
            "incomplete child proof identity"
        );
        let mut input = Keccak256::new();
        input.update(keccak256(b"METIS_PROVER_INPUT_V1"));
        input.update(route.verifying_key_id);
        input.update(route.format_id);
        input.update(self.as_ssz_bytes());
        let mut task = Keccak256::new();
        task.update(keccak256(b"METIS_TASK_ID_V1"));
        task.update([kind]);
        task.update(route.program_id);
        task.update(input.finalize());
        Ok(task.finalize())
    }
}

fn statement_hash(domain: &[u8], statement: &impl Encode, required: &[[u8; 32]]) -> Result<B256> {
    ensure!(!required.contains(&[0; 32]), "incomplete proof statement");
    let mut hash = Keccak256::new();
    hash.update(keccak256(domain));
    hash.update(statement.as_ssz_bytes());
    Ok(hash.finalize())
}

#[derive(Debug, Encode, Decode)]
pub struct SignatureStatement {
    pub signature_proof_version: crate::SignatureProofVersion,
    pub accumulator_in: [u8; 32],
    pub accumulator_out: [u8; 32],
    pub historical_context: [u8; 32],
}

impl SignatureStatement {
    pub fn commitment(&self, kind: u8) -> Result<B256> {
        ensure!(
            self.signature_proof_version == crate::SignatureProofVersion::V1,
            "unsupported signature proof version"
        );
        let domain: &[u8] = match kind {
            SIGNATURE_LEAF => b"METIS_SIGNATURE_LEAF_V1",
            SIGNATURE_RECURSIVE => b"METIS_SIGNATURE_RECURSIVE_V1",
            _ => anyhow::bail!("invalid signature statement kind"),
        };
        statement_hash(
            domain,
            self,
            &[
                self.accumulator_in,
                self.accumulator_out,
                self.historical_context,
            ],
        )
    }
}

#[derive(Debug, PartialEq, Eq, Encode, Decode)]
pub struct AvailabilityStatement {
    pub da_codec_version: crate::DACodecVersion,
    pub batch_id: [u8; 32],
    pub replay_commitment: [u8; 32],
    pub auth_list_commitment: [u8; 32],
    pub blob_hashes_root: [u8; 32],
}

impl AvailabilityStatement {
    pub fn commitment(&self) -> Result<B256> {
        ensure!(
            self.da_codec_version == crate::DACodecVersion::V1,
            "unsupported DA codec version"
        );
        statement_hash(
            b"METIS_DA_STATEMENT_V2",
            self,
            &[
                self.batch_id,
                self.replay_commitment,
                self.auth_list_commitment,
                self.blob_hashes_root,
            ],
        )
    }
}

#[derive(Debug, PartialEq, Eq, Encode, Decode)]
pub struct HistoryStatement {
    pub history_version: crate::HistoryVersion,
    /// Execution Genesis hash of the Ethereum network authenticated by the Registry.
    pub ethereum_network: [u8; 32],
    pub registry_instance: [u8; 32],
    pub checkpoint: [u8; 32],
    pub facts: [u8; 32],
}

impl HistoryStatement {
    /// Every registered nonzero version has a stable statement identity.
    /// Proving or accepting it also requires the matching approved program.
    pub fn commitment(&self) -> Result<B256> {
        ensure!(self.history_version.0 != 0, "unregistered History version");
        statement_hash(
            b"METIS_HISTORY_STATEMENT_V1",
            self,
            &[
                self.ethereum_network,
                self.registry_instance,
                self.checkpoint,
                self.facts,
            ],
        )
    }
}

#[derive(Debug, Encode, Decode)]
pub struct SettlementStatement {
    pub proof_config_hash: [u8; 32],
    pub public_values_hash: [u8; 32],
}

impl SettlementStatement {
    pub fn commitment(&self) -> Result<B256> {
        statement_hash(
            b"METIS_SETTLEMENT_STATEMENT_V2",
            self,
            &[self.proof_config_hash, self.public_values_hash],
        )
    }
}

/// Commit only to activations through the selected version, inclusive.
/// The initial version uses an empty array. Checking the complete plan for
/// a boundary is a separate obligation at the batch's execution times.
pub fn schedule_commitment(
    schedule: &crate::Schedule,
    version: crate::ProtocolVersion,
) -> Result<B256> {
    let initial = schedule.initial_version();
    let all = schedule.upgrades();
    let count = all.partition_point(|u| u.version.0 <= version.0);
    ensure!(
        version == initial || all[..count].last().is_some_and(|u| u.version == version),
        "proof version absent from protocol schedule"
    );
    let prefix: Vec<_> = all[..count]
        .iter()
        .map(|u| (u.timestamp, u.version.0))
        .collect();
    Ok(keccak256(
        (
            keccak256(b"METIS_SOURCE_PROFILE_SCHEDULE_V1"),
            initial.0,
            prefix,
        )
            .abi_encode_params(),
    ))
}

/// The rule source for one network. Native clients select their registered
/// release. A proof receives only the historical prefix authenticated by
/// journal word four. Neither path can replace the other process-wide.
#[derive(Clone, Copy, Debug)]
pub struct ReplaySchedule<'a> {
    network: B256,
    selected: Option<crate::ProtocolVersion>,
    plan: &'a crate::Schedule,
}

impl<'a> ReplaySchedule<'a> {
    pub fn client(network: B256) -> Self {
        Self {
            network,
            selected: None,
            plan: crate::Schedule::for_instance(network),
        }
    }

    /// The network, selected version and public commitment must come from
    /// the approved proof context. Reject any unauthenticated suffix.
    pub fn from_witness(
        network: B256,
        version: crate::ProtocolVersion,
        public_commitment: B256,
        witness: &'a crate::Schedule,
    ) -> Result<Self> {
        ensure!(
            witness.version_at(u64::MAX) == version
                && schedule_commitment(witness, version)? == public_commitment,
            "Witness schedule differs from public prefix"
        );
        Ok(Self {
            network,
            selected: Some(version),
            plan: witness,
        })
    }

    /// A Witness plan is restricted to the version in its journal.
    pub fn selected_version(self) -> Option<crate::ProtocolVersion> {
        self.selected
    }

    pub fn network(self) -> B256 {
        self.network
    }

    /// Every new Open must use this Batch's selected version. Historical
    /// enqueue decoding and pending EL transitions use the entire prefix.
    pub fn open_rules(self, time: u64) -> Result<&'static crate::ProtocolRules> {
        let rules = self.plan.rules_at(time)?;
        ensure!(
            self.selected.is_none_or(|v| v == rules.protocol_version),
            "Open outside proof version"
        );
        Ok(rules)
    }

    pub fn plan(self) -> &'a crate::Schedule {
        self.plan
    }
}

/// Append one canonical unsigned SSZ record to the Batch fold.
pub fn append_replay_height(prior: B256, height: u64, inputs: &[u8]) -> Result<B256> {
    ensure!(
        inputs.len() <= crate::normal::MAX_RECORD_BYTES,
        "replay inputs exceed record size limit"
    );

    // One call over the whole record: a Guest runs `keccak256` on its
    // precompile, and the incremental hasher in software. The domain, the
    // height and the length come first: 32 + 8 + 4 bytes.
    let mut record = Vec::with_capacity(44 + inputs.len());
    record.extend_from_slice(keccak256(b"METIS_REPLAY_RECORD_V1").as_slice());
    record.extend_from_slice(&height.to_be_bytes());
    record.extend_from_slice(&u32::try_from(inputs.len())?.to_be_bytes());
    record.extend_from_slice(inputs);

    let mut step = Keccak256::new();
    step.update(keccak256(b"METIS_REPLAY_STEP_V1"));
    step.update(prior);
    step.update(keccak256(record));
    Ok(step.finalize())
}

/// Start the canonical record fold for a complete Batch. DA and the first
/// State shard use the same endpoints, regardless of the shard boundaries.
pub fn initial_replay_commitment(network: B256, start: u64, end: u64, parent: B256) -> B256 {
    let mut hash = Keccak256::new();
    hash.update(keccak256(b"METIS_REPLAY_INIT_V1"));
    hash.update(network);
    hash.update(start.to_be_bytes());
    hash.update(end.to_be_bytes());
    hash.update(parent);
    hash.finalize()
}

/// Public State statement. TaskInputs commits the range and parent anchor.
/// The accumulator fields cover ordered signing obligations. The replay
/// fields separately cover the canonical unsigned records.
#[derive(Debug, Clone, Decode, Encode)]
pub struct StateStatement {
    pub post_anchor: [u8; 32],
    pub accumulator_in: [u8; 32],
    pub accumulator_out: [u8; 32],
    pub replay_in: [u8; 32],
    pub replay_out: [u8; 32],
    pub records: [u8; 32],
    pub requests: [u8; 32],
    /// Ethereum facts digest for this interval. The aggregate covers the canonical
    /// union of shard facts and must match the History statement's facts field.
    pub authentication: [u8; 32],
    pub schedule: [u8; 32],
}

impl StateStatement {
    pub fn commitment(&self) -> Result<B256> {
        statement_hash(
            b"METIS_STATE_STATEMENT_V1",
            self,
            &[
                self.post_anchor,
                self.accumulator_in,
                self.accumulator_out,
                self.replay_in,
                self.replay_out,
                self.records,
                self.requests,
                self.authentication,
                self.schedule,
            ],
        )
    }
}

pub struct StateShard {
    pub route: ProgramRoute,
    pub inputs: TaskInputs,
    pub statement: StateStatement,
    pub facts: HistoryFacts,
}

/// Trusted Batch context reconstructed independently from the Manifest,
/// historical schedule, expected anchors and Settlement configuration.
pub struct StateBatch {
    pub network: B256,
    pub settlement: B256,
    pub protocol_version: crate::ProtocolVersion,
    pub start_height: u64,
    pub end_height: u64,
    pub parent_block_id: B256,
    pub last_block_id: B256,
    pub parent_anchor: B256,
    pub post_anchor: B256,
    pub batch_id: B256,
    pub schedule_commitment: B256,
    pub ethereum_genesis: B256,
    pub authentication: B256,
    pub start_execution_time: u64,
    pub end_execution_time: u64,
    pub auth_list_commitment: B256,
    pub replay_commitment: B256,
}

impl StateBatch {
    /// Check the connections between verified State proofs in the approved
    /// order. The caller must authenticate each proof and its public fields.
    pub fn verify_shards(
        &self,
        schedule: &crate::Schedule,
        approved: &[Dependency],
        shards: &[StateShard],
    ) -> Result<()> {
        ensure!(
            self.start_execution_time > 0
                && self.start_execution_time <= self.end_execution_time
                && (self.start_height != self.end_height
                    || self.start_execution_time == self.end_execution_time)
                && schedule.version_at(self.start_execution_time) == self.protocol_version
                && schedule.version_at(self.end_execution_time) == self.protocol_version,
            "invalid State execution time or protocol boundary"
        );
        let prefix = schedule_commitment(schedule, self.protocol_version)?;
        ensure!(
            prefix == self.schedule_commitment,
            "State schedule differs from journal"
        );
        ensure!(
            !shards.is_empty() && shards.len() == approved.len(),
            "incomplete State proofs"
        );
        let mut height = self
            .start_height
            .checked_sub(1)
            .ok_or_else(|| anyhow::anyhow!("invalid State batch start"))?;
        let mut parent = self.parent_block_id.0;
        let mut anchor = self.parent_anchor.0;
        let mut replay = initial_replay_commitment(
            self.network,
            self.start_height,
            self.end_height,
            self.parent_block_id,
        )
        .0;
        let mut auth = crate::signature_batch::initial_auth_list_commitment(
            self.network,
            self.protocol_version,
            self.start_height,
            self.end_height,
            self.parent_block_id,
        )
        .0;
        let mut facts = HistoryFacts::default();
        for (shard, expected) in shards.iter().zip(approved) {
            let inputs = &shard.inputs;
            let statement = &shard.statement;
            ensure!(
                shard.route == expected.route
                    && inputs.task_id(STATE, &shard.route)?.0 == expected.task
                    && statement.commitment()?.0 == inputs.statement,
                "State proof differs from approved task"
            );
            ensure!(
                inputs.network == self.network.0
                    && inputs.settlement == self.settlement.0
                    && inputs.batch_ref == self.batch_id.0
                    && inputs.protocol_version == self.protocol_version
                    && statement.schedule == prefix.0,
                "State proof outside Batch context"
            );
            ensure!(
                height.checked_add(1) == Some(inputs.start_height)
                    && inputs.end_height <= self.end_height
                    && inputs.parent_block_id == parent
                    && inputs.parent_anchor == anchor
                    && statement.replay_in == replay
                    && statement.accumulator_in == auth,
                "discontinuous State proofs"
            );
            ensure!(
                statement.authentication
                    == shard
                        .facts
                        .commitment(self.network, self.ethereum_genesis)?
                        .0,
                "State shard opened different historical facts"
            );
            facts.extend(shard.facts.iter())?;
            height = inputs.end_height;
            parent = inputs.last_block_id;
            anchor = statement.post_anchor;
            replay = statement.replay_out;
            auth = statement.accumulator_out;
        }
        ensure!(
            height == self.end_height
                && parent == self.last_block_id.0
                && anchor == self.post_anchor.0
                && replay == self.replay_commitment.0
                && auth == self.auth_list_commitment.0
                && facts.commitment(self.network, self.ethereum_genesis)? == self.authentication,
            "State proof endpoint mismatch"
        );
        Ok(())
    }
}
