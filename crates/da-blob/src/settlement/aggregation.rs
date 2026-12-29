//! Check the statements of independently verified child proofs. The backend
//! verifies the proof bytes for each exact task and approved program route.
use super::{
    BatchManifest, HistoryStatement, HistoryWitness, MAX_SETTLEMENT_BATCHES, SettlementApproval,
    SettlementPublicValues,
};
use alloy_primitives::{B256, keccak256};
use alloy_sol_types::SolValue;
use anyhow::{Result, ensure};
use metis_protocol::{
    HistoryVersion, ReplaySchedule, SignatureProofVersion,
    l1::history::HistoryFacts,
    proof_artifact::{
        DATA_AVAILABILITY, HISTORY, PUBLIC_SIGNATURE_RANGE, ProgramRoute, SETTLEMENT_AGGREGATION,
        STATE, StateStatement, TaskInputs, initial_replay_commitment,
    },
    signature_batch::{SignaturePublicValues, initial_auth_list_commitment},
};

#[derive(Clone)]
pub struct SettlementTask {
    pub kind: u8,
    pub route: ProgramRoute,
    pub inputs: TaskInputs,
}

/// The openings of a single State proof, including all actual Ethereum
/// facts consumed in this Batch. The DA and signature tasks open separately.
#[derive(Clone)]
pub struct SettlementBatch<'a> {
    pub manifest: BatchManifest,
    pub state: StateStatement,
    pub facts: HistoryFacts,
    /// Actual authenticated contexts of the two independently verified
    /// children. These are outside the five-field statement and journal.
    pub da_schedule: ReplaySchedule<'a>,
    pub signature_schedule: ReplaySchedule<'a>,
}

/// One checkpoint covers the canonical union of facts across the whole range.
/// The caller reads registered_version at the authenticated Registry proxy.
pub struct SettlementProofs<'a> {
    pub public: &'a SettlementPublicValues,
    pub registered_version: HistoryVersion,
    pub witness: &'a HistoryWitness,
    pub history: &'a HistoryStatement,
    pub batches: &'a [SettlementBatch<'a>],
    pub children: &'a [SettlementTask],
}

impl SettlementTask {
    fn check_scope(
        &self,
        parent: &TaskInputs,
        first: &BatchManifest,
        last: &BatchManifest,
        id: B256,
        anchor: B256,
    ) -> Result<()> {
        let i = &self.inputs;
        ensure!(
            i.network == first.network_instance_id.0
                && i.settlement == parent.settlement
                && i.protocol_version == parent.protocol_version
                && i.start_height == first.start_height
                && i.end_height == last.end_height
                && i.parent_block_id == first.parent_block_id.0
                && i.last_block_id == last.last_block_id.0
                && i.batch_ref == id.0
                && (i.parent_anchor == [0; 32] || i.parent_anchor == anchor.0)
                && (i.history_checkpoint == [0; 32]
                    || i.history_checkpoint == parent.history_checkpoint),
            "settlement task outside approved range"
        );
        Ok(())
    }
}

impl SettlementApproval<'_> {
    /// One (State, DA, Signature) triple per ordered Batch, then exactly
    /// one shared History proof. Only the two range-wide tasks use the
    /// BatchCommitment in TaskInputs.batch_ref. Every triple uses its BatchID.
    pub fn check_settlement(
        &self,
        task: &SettlementTask,
        proofs: SettlementProofs<'_>,
    ) -> Result<()> {
        let SettlementProofs {
            public,
            registered_version,
            witness,
            history,
            batches,
            children,
        } = proofs;
        let i = &task.inputs;
        ensure!(
            task.kind == SETTLEMENT_AGGREGATION
                && (1..=MAX_SETTLEMENT_BATCHES).contains(&batches.len())
                && children.len() == 3 * batches.len() + 1
                && i.dependencies.len() == children.len(),
            "incomplete settlement dependencies"
        );
        i.task_id(task.kind, &task.route)?;
        let manifests: Vec<_> = batches.iter().map(|b| b.manifest.clone()).collect();
        let first = &manifests[0];
        let last = &manifests[manifests.len() - 1];
        let approved = self.program(public, first, registered_version)?;
        let parent = keccak256(public.parent.abi_encode());
        ensure!(
            i.protocol_version == approved.protocol_version
                && task.route == approved.aggregation
                && task.route.program_id
                    == approved.config.settlement_program.aggregationProgramID.0
                && i.settlement == public.instance.0
                && i.history_checkpoint == public.historyCheckpointID.0,
            "unapproved settlement route or checkpoint"
        );
        task.check_scope(i, first, last, public.batchCommitment, parent)?;
        for (dependency, child) in i.dependencies.iter().zip(children) {
            ensure!(
                approved.children.get(&child.kind) == Some(&child.route)
                    && dependency.route == child.route
                    && dependency.task == child.inputs.task_id(child.kind, &child.route)?.0,
                "unapproved settlement child task or route"
            );
        }
        let mut anchor = parent;
        let mut union = HistoryFacts::default();
        let genesis = self.route.history.genesis_hash;
        let (shared, groups) = children.split_last().unwrap();
        for (batch, group) in batches.iter().zip(groups.as_chunks::<3>().0) {
            batch.check(i, anchor, genesis, public.scheduleCommitment, group)?;
            anchor = batch.state.post_anchor.into();
            union.extend(batch.facts.iter())?;
        }
        ensure!(
            anchor == keccak256(public.post.abi_encode()),
            "wrong terminal State anchor"
        );
        shared.check_scope(i, first, last, public.batchCommitment, parent)?;
        ensure!(
            shared.kind == HISTORY && shared.inputs.statement == history.commitment()?.0,
            "wrong shared History task"
        );
        witness.registration.check_coverage(&union)?;
        let expected = self.statement(
            public,
            &manifests,
            registered_version,
            witness,
            union.commitment(public.network, genesis)?,
            history,
        )?;
        ensure!(
            i.statement == expected.commitment()?.0,
            "unexpected settlement journal"
        );
        Ok(())
    }
}

impl SettlementBatch<'_> {
    fn check(
        &self,
        parent: &TaskInputs,
        anchor: B256,
        genesis: B256,
        schedule: B256,
        group: &[SettlementTask; 3],
    ) -> Result<()> {
        let m = &self.manifest;
        for context in [self.da_schedule, self.signature_schedule] {
            ensure!(
                context.network() == m.network_instance_id
                    && context.selected_version() == Some(parent.protocol_version)
                    && metis_protocol::proof_artifact::schedule_commitment(
                        context.plan(),
                        parent.protocol_version
                    )? == schedule,
                "child context differs from approved schedule"
            );
        }
        let id = m.id();
        for (child, kind) in group
            .iter()
            .zip([STATE, DATA_AVAILABILITY, PUBLIC_SIGNATURE_RANGE])
        {
            ensure!(child.kind == kind, "unexpected settlement child order");
            child.check_scope(parent, m, m, id, anchor)?;
        }
        let s = &self.state;
        let auth = initial_auth_list_commitment(
            m.network_instance_id,
            parent.protocol_version,
            m.start_height,
            m.end_height,
            m.parent_block_id,
        );
        let replay = initial_replay_commitment(
            m.network_instance_id,
            m.start_height,
            m.end_height,
            m.parent_block_id,
        );
        ensure!(
            s.commitment()?.0 == group[0].inputs.statement
                && s.schedule == schedule.0
                && s.accumulator_in == auth.0
                && s.accumulator_out == m.auth_list_commitment.0
                && s.replay_in == replay.0
                && s.replay_out == m.replay_commitment.0
                && s.authentication == self.facts.commitment(m.network_instance_id, genesis)?.0,
            "State proof differs from Manifest, history facts or schedule"
        );
        ensure!(
            m.statement().commitment()?.0 == group[1].inputs.statement,
            "DA proof differs from Manifest"
        );
        let signature = SignaturePublicValues {
            network_instance_id: m.network_instance_id,
            protocol_version: parent.protocol_version,
            signature_proof_version: SignatureProofVersion::V1,
            start_height: m.start_height,
            end_height: m.end_height,
            parent_block_id: m.parent_block_id,
            last_block_id: m.last_block_id,
            auth_list_commitment: m.auth_list_commitment,
        };
        ensure!(
            signature.context_id().0 == group[2].inputs.statement,
            "signature context differs from Manifest"
        );
        Ok(())
    }
}
