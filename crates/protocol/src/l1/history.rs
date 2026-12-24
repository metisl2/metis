//! Native verification of registered history witnesses. The caller
//! authenticates the approved Registry proxy and checkpointVersions[id].
use super::{
    GLOAS_PARENT_HASH, HOODI_GENESIS, HOODI_GLOAS_SLOT, MAINNET, MINIMAL, Preset, beacon, branch,
    bytes, fixed, list, num, word,
};
use crate::{HistoryVersion, proof_artifact::HistoryStatement};
use alloy_primitives::{B256, Keccak256, b256, keccak256};
use alloy_sol_types::SolValue;
use anyhow::{Result, ensure};
use serde::Deserialize;
use serde_json::Value;
use std::collections::BTreeMap;

const GLOAS_BLOCK_ROOTS: u64 = 352;
const GLOAS_SUMMARIES: u64 = 2950;
const SUMMARY_LIST_DEPTH: u32 = 24;

/// Stable deployment identity. Registration version is per checkpoint.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HistoryRoute {
    pub genesis_hash: B256,
    pub history_instance: B256,
}

/// The Guest selects immutable rules using only the authenticated Ethereum
/// execution genesis hash and HistoryVersion. No Host or Witness parameters
/// can select a different fork, Beacon preset or SSZ layout.
#[derive(Clone, Copy)]
struct HistoryRules {
    genesis_hash: B256,
    version: HistoryVersion,
    preset: &'static Preset,
}

// Frozen inputs for the development H1 program only. No production network
// is approved here. A new program may add rules without rebuilding this one.
const DEVELOPMENT_PROGRAM: &[HistoryRules] = &[
    HistoryRules {
        genesis_hash: b256!("371a1b088ca19a07133eeb71aadb520d35b3857ab2097707c54aaae5f99531e6"),
        version: HistoryVersion::V1,
        preset: &MINIMAL,
    },
    HistoryRules {
        genesis_hash: HOODI_GENESIS,
        version: HistoryVersion::V1,
        preset: &MAINNET,
    },
];

/// Network is the Ethereum execution genesis hash, instance is the Registry.
#[derive(Clone, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct HistoryCheckpoint {
    pub network: B256,
    pub instance: B256,
    pub epoch: u64,
    pub slot: u64,
    pub block_root: B256,
    pub state_root: B256,
    pub history_version: HistoryVersion,
}

impl HistoryCheckpoint {
    /// Eight static ABI words (256 bytes). Epoch [96,128) and the actual
    /// finalized slot [128,160) are big-endian uint64 with 24 leading zero
    /// bytes. HistoryVersion [224,256) is big-endian uint32 following 28
    /// zero bytes. Recomputing an ID does not approve the History program.
    pub fn id(&self) -> Result<B256> {
        ensure!(self.history_version.0 != 0, "unregistered History version");
        Ok(keccak256(
            (
                keccak256(b"METIS_HISTORY_CHECKPOINT_V1"),
                self.network,
                self.instance,
                self.epoch,
                self.slot,
                self.block_root,
                self.state_root,
                self.history_version.0,
            )
                .abi_encode_params(),
        ))
    }

    /// Reject a checkpoint that cannot cover the required interval before
    /// scheduling proofs. Earlier slots still require authenticated SSZ paths.
    pub fn check_coverage(&self, facts: &HistoryFacts) -> Result<()> {
        ensure!(
            facts
                .0
                .last_key_value()
                .is_some_and(|(_, last)| last.slot < self.slot
                    || last.slot == self.slot && last.beacon_root == self.block_root),
            "checkpoint does not cover the historical facts"
        );
        Ok(())
    }

    /// Authenticate against the version stored for this ID, independent of
    /// the initial Registry version and the version used for new registrations.
    pub fn verify(
        &self,
        route: &HistoryRoute,
        registered_id: B256,
        registered_version: HistoryVersion,
    ) -> Result<RegisteredCheckpoint<'_>> {
        ensure!(
            self.network == route.genesis_hash
                && self.instance == route.history_instance
                && self.history_version == registered_version
                && ![
                    self.network,
                    self.instance,
                    self.block_root,
                    self.state_root
                ]
                .contains(&B256::ZERO),
            "checkpoint differs from approved Registry or registration version"
        );
        ensure!(
            self.id()? == registered_id,
            "wrong registered checkpoint ID"
        );
        Ok(RegisteredCheckpoint {
            checkpoint: self,
            id: registered_id,
        })
    }
}

/// The State side independently authenticates the complete execution
/// header. These are the three fields required to match its historical use.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct HistoryFact {
    pub slot: u64,
    pub beacon_root: B256,
    pub execution_hash: B256,
}

impl From<&super::Anchor> for HistoryFact {
    fn from(anchor: &super::Anchor) -> Self {
        Self {
            slot: anchor.slot,
            beacon_root: anchor.finalized.into(),
            execution_hash: anchor.execution.into(),
        }
    }
}

/// The State relation records both the parent and every actual UPDATE,
/// including failed candidates. The same union is used across all Batches.
#[derive(Debug, Default, Clone, PartialEq, Eq)]
pub struct HistoryFacts(BTreeMap<u64, HistoryFact>);

impl HistoryFacts {
    pub fn insert(&mut self, fact: HistoryFact) -> Result<()> {
        ensure!(
            fact.beacon_root != B256::ZERO && fact.execution_hash != B256::ZERO,
            "missing historical fact"
        );
        let known = self.0.entry(fact.slot).or_insert(fact);
        ensure!(*known == fact, "conflicting historical facts at one slot");
        Ok(())
    }

    pub fn extend(&mut self, facts: impl IntoIterator<Item = HistoryFact>) -> Result<()> {
        for fact in facts {
            self.insert(fact)?;
        }
        Ok(())
    }

    pub fn iter(&self) -> impl ExactSizeIterator<Item = HistoryFact> + '_ {
        self.0.values().copied()
    }

    /// Hash the domain, two network identities, one-byte Anchor tag and
    /// BE64 count, then BE64(slot) and the two 32-byte hashes in slot order.
    pub fn commitment(&self, network: B256, ethereum_genesis: B256) -> Result<B256> {
        ensure!(
            network != B256::ZERO && ethereum_genesis != B256::ZERO && !self.0.is_empty(),
            "missing network or historical facts"
        );
        let mut h = Keccak256::new();
        h.update(keccak256(b"METIS_HISTORY_FACTS_V1"));
        h.update(network);
        h.update(ethereum_genesis);
        h.update([1]);
        h.update(u64::try_from(self.0.len())?.to_be_bytes());
        for fact in self.iter() {
            h.update(fact.slot.to_be_bytes());
            h.update(fact.beacon_root);
            h.update(fact.execution_hash);
        }
        Ok(h.finalize())
    }
}

#[derive(Clone, Copy)]
pub struct RegisteredCheckpoint<'a> {
    checkpoint: &'a HistoryCheckpoint,
    id: B256,
}

impl<'a> RegisteredCheckpoint<'a> {
    /// Reconstruct the expected statement for a verified child. This step
    /// alone does not authenticate any fact. The History program must use
    /// HistoryVerifier::verify_facts to produce its own verified output.
    pub fn statement(&self, facts: B256) -> HistoryStatement {
        HistoryStatement {
            history_version: self.checkpoint.history_version,
            ethereum_network: self.checkpoint.network.0,
            registry_instance: self.checkpoint.instance.0,
            checkpoint: self.id.0,
            facts: facts.0,
        }
    }

    /// Fail closed unless this program approves the registered pair.
    /// Call before processing any history openings.
    pub fn for_program(&self) -> Result<HistoryVerifier<'a>> {
        self.select(DEVELOPMENT_PROGRAM)
    }

    fn select(&self, program: &[HistoryRules]) -> Result<HistoryVerifier<'a>> {
        let c = self.checkpoint;
        let mut matches = program
            .iter()
            .filter(|r| r.genesis_hash == c.network && r.version == c.history_version);
        let Some(&rules) = matches.next() else {
            anyhow::bail!("unapproved Ethereum genesis or History version")
        };
        ensure!(matches.next().is_none(), "ambiguous History rules");
        if c.network == HOODI_GENESIS {
            ensure!(
                c.slot > HOODI_GLOAS_SLOT && c.epoch >= HOODI_GLOAS_SLOT / MAINNET.slots_per_epoch,
                "pre-upgrade Hoodi registration"
            );
        }
        Ok(HistoryVerifier {
            registration: *self,
            rules,
        })
    }
}

/// A historical block requires an SSZ state path. The registered block
/// itself is already pinned by its header root and state root.
#[derive(Clone, Copy)]
pub enum HistoryOpening<'a> {
    Historical(&'a Value),
    Checkpoint {
        block: &'a Value,
        execution_branch: &'a Value,
    },
}

/// SSZ verification is available only with rules approved by this program.
pub struct HistoryVerifier<'a> {
    registration: RegisteredCheckpoint<'a>,
    rules: HistoryRules,
}

impl HistoryVerifier<'_> {
    /// The State relation supplies the canonical required set in slot order.
    /// Emit a History statement only after checking one opening per unique
    /// fact under this registration and its program-selected Beacon rules.
    pub fn verify_facts(
        &self,
        network: B256,
        required: &HistoryFacts,
        openings: &[HistoryOpening<'_>],
    ) -> Result<HistoryStatement> {
        let facts = required.iter();
        ensure!(
            facts.len() == openings.len(),
            "history openings do not cover the fact set"
        );
        for (fact, opening) in facts.zip(openings) {
            match opening {
                HistoryOpening::Historical(value) => self.verify_opening(fact, value)?,
                HistoryOpening::Checkpoint {
                    block,
                    execution_branch,
                } => self.verify_checkpoint_block(fact, block, execution_branch)?,
            }
        }
        Ok(self
            .registration
            .statement(required.commitment(network, self.registration.checkpoint.network)?))
    }

    /// Open the requested Beacon block in the registered Gloas state.
    /// Its bid authenticates the completed execution parent.
    fn verify_opening(&self, required: HistoryFact, opening: &Value) -> Result<()> {
        let c = self.registration.checkpoint;
        let block = &opening["Block"];
        let slot = num(&block["slot"])?;
        let root = beacon(block)?;
        ensure!(
            slot == required.slot && root == required.beacon_root.0 && slot < c.slot,
            "unexpected historical Beacon block"
        );
        let state = list(&opening["StateBranch"])?;
        branch(root, state, self.block_index(slot, state)?, c.state_root.0)?;
        // Match the exact RLP of the independently authenticated header.
        // Hash equality also binds the state root and all historical fees.
        let rlp = bytes(&opening["ExecutionRLP"])?;
        let hash = keccak256(&rlp);
        if c.network == HOODI_GENESIS {
            // Decode the slot without narrowing the independent uint256 base fee.
            let fields: Vec<alloy_primitives::Bytes> = alloy_rlp::decode_exact(&rlp)?;
            ensure!(
                fields.len() == 23
                    && fields[21].len() == 32
                    && fields[22].len() <= 8
                    && fields[22].first() != Some(&0),
                "Amsterdam header required"
            );
            let parent = alloy_primitives::U64::from_be_slice(&fields[22]).to::<u64>();
            ensure!(
                (HOODI_GLOAS_SLOT..slot).contains(&parent),
                "pre-upgrade Hoodi execution parent"
            );
        }
        ensure!(
            hash == required.execution_hash,
            "unexpected historical execution"
        );
        self.verify_execution(required, block, &opening["ExecutionBranch"])
    }

    /// For the finalized block itself, compare its header directly with
    /// both registered roots. Its execution hash comes from the State fact.
    fn verify_checkpoint_block(
        &self,
        required: HistoryFact,
        block: &Value,
        execution_branch: &Value,
    ) -> Result<()> {
        let c = self.registration.checkpoint;
        ensure!(
            required.slot == c.slot
                && num(&block["slot"])? == c.slot
                && required.beacon_root == c.block_root
                && beacon(block)? == c.block_root.0
                && fixed::<32>(&block["state_root"])? == c.state_root.0,
            "block differs from registered checkpoint"
        );
        self.verify_execution(required, block, execution_branch)
    }

    fn verify_execution(&self, required: HistoryFact, block: &Value, proof: &Value) -> Result<()> {
        ensure!(
            self.rules.genesis_hash != HOODI_GENESIS || required.slot > HOODI_GLOAS_SLOT,
            "pre-upgrade Hoodi historical fact"
        );
        branch(
            required.execution_hash.0,
            list(proof)?,
            GLOAS_PARENT_HASH as u64,
            fixed(&block["body_root"])?,
        )
    }

    fn block_index(&self, slot: u64, state: &[Value]) -> Result<u64> {
        let checkpoint = self.registration.checkpoint.slot;
        let window = self.rules.preset.historical_slots;
        let count = checkpoint / window;
        ensure!(
            count <= 1 << SUMMARY_LIST_DEPTH,
            "unsupported history extent"
        );
        let field = if checkpoint - slot <= window {
            GLOAS_BLOCK_ROOTS
        } else {
            // Post-Capella genesis. Verify the length sibling above the
            // block vector, Summary container and 24-level SSZ list tree.
            let length = (window.ilog2() + 1 + SUMMARY_LIST_DEPTH) as usize;
            ensure!(
                state.len() > length && fixed::<32>(&state[length])? == word(count),
                "wrong historical summary extent"
            );
            (((GLOAS_SUMMARIES * 2) << SUMMARY_LIST_DEPTH) + slot / window) * 2
        };
        Ok(field * window + slot % window)
    }
}

#[cfg(test)]
mod tests;
