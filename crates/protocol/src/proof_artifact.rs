//! Public proof delivery shared with external provers and independent verifiers.
use alloy_primitives::{B256, Keccak256, keccak256};
use anyhow::{Result, ensure};
use ssz::Encode;
use ssz_derive::{Decode, Encode};
use ssz_types::{
    VariableList,
    typenum::{U864, U16777216},
};

pub const SIGNATURE_RANGE_PROOF: u8 = 1;
pub const SETTLEMENT_RANGE_PROOF: u8 = 2;

#[derive(Debug, Decode, Encode)]
pub struct ProofArtifact {
    pub kind: u8,
    pub program_id: [u8; 32],
    pub verifying_key_id: [u8; 32],
    pub format_id: [u8; 32],
    pub public_values: VariableList<u8, U864>,
    pub proof: VariableList<u8, U16777216>,
}

impl ProofArtifact {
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
                self.public_values.len() == 27 * 32,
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

#[derive(Debug, Decode, Encode)]
pub struct ProgramRoute {
    pub program_id: [u8; 32],
    pub verifying_key_id: [u8; 32],
    pub format_id: [u8; 32],
}

#[derive(Debug, Decode, Encode)]
pub struct Dependency {
    pub task: [u8; 32],
    pub route: ProgramRoute,
}

#[derive(Debug, Decode, Encode)]
pub struct TaskInputs {
    pub network: [u8; 32],
    pub settlement: [u8; 32],
    pub source_profile: [u8; 32],
    pub start_height: u64,
    pub end_height: u64,
    pub parent_block_id: [u8; 32],
    pub last_block_id: [u8; 32],
    pub parent_anchor: [u8; 32],
    pub batch_id: [u8; 32],
    pub history_checkpoint: [u8; 32],
    pub statement: [u8; 32],
    pub dependencies: VariableList<Dependency, ssz_types::typenum::U1024>,
}

impl TaskInputs {
    pub fn task_id(&self, kind: u8, route: &ProgramRoute, profile: [u8; 32]) -> Result<B256> {
        ensure!(
            (1..=7).contains(&kind)
                && self.start_height > 0
                && self.end_height >= self.start_height,
            "invalid prover task kind or range"
        );
        ensure!(
            [
                route.program_id,
                route.verifying_key_id,
                route.format_id,
                profile,
                self.network,
                self.source_profile,
                self.parent_block_id,
                self.last_block_id,
                self.statement
            ]
            .iter()
            .all(|id| *id != [0; 32]),
            "incomplete prover task identity"
        );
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
        task.update(profile);
        task.update(input.finalize());
        Ok(task.finalize())
    }
}
