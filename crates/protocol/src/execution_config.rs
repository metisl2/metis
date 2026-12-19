//! Consensus encoding for the registered Metis execution configuration.

use crate::{BlockID, Hash, HeaderRoot, ProtocolVersion, derive_block_id};
use tree_hash::TreeHash;
use tree_hash_derive::TreeHash;

#[derive(TreeHash, ssz_derive::Encode, ssz_derive::Decode)]
pub struct GenesisHeader {
    pub network_instance_id: [u8; 32],
    pub protocol_version: ProtocolVersion,
    pub h: u64,
    pub e: u64,
    pub chain_id: u64,
    pub consensus_state_root: [u8; 32],
    pub execution_block_hash: [u8; 32],
    pub execution_config_root: [u8; 32],
}

impl GenesisHeader {
    pub fn block_id(&self) -> BlockID {
        derive_block_id(HeaderRoot(Hash(self.tree_hash_root().0)))
    }
}

#[derive(Clone, TreeHash)]
pub struct ExecutionConfig {
    terminal_total_difficulty: u64,
    fork_blocks: ForkBlocks,
    fork_times: ForkTimes,
    blob_schedule: BlobSchedule,
}

impl ExecutionConfig {
    pub(crate) const fn amsterdam() -> Self {
        let disabled = ForkActivation {
            enabled: false,
            activation: 0,
        };
        let at_genesis = ForkActivation {
            enabled: true,
            activation: 0,
        };
        Self {
            terminal_total_difficulty: 0,
            fork_blocks: ForkBlocks {
                homestead: at_genesis,
                eip150: at_genesis,
                eip155: at_genesis,
                eip158: at_genesis,
                byzantium: at_genesis,
                constantinople: at_genesis,
                petersburg: at_genesis,
                istanbul: at_genesis,
                muir_glacier: at_genesis,
                berlin: at_genesis,
                london: at_genesis,
                arrow_glacier: at_genesis,
                gray_glacier: at_genesis,
                dao: disabled,
                merge_netsplit: disabled,
            },
            fork_times: ForkTimes {
                shanghai: at_genesis,
                cancun: at_genesis,
                prague: at_genesis,
                osaka: at_genesis,
                amsterdam: at_genesis,
                bpo1: disabled,
                bpo2: disabled,
                bpo3: disabled,
                bpo4: disabled,
                bpo5: disabled,
                bogota: disabled,
                ubt: disabled,
            },
            // Cancun is the required older geth entry. Amsterdam inherits
            // Prague with the L2 BPO forks disabled.
            blob_schedule: BlobSchedule {
                cancun: BlobParameters {
                    target: 3,
                    max: 6,
                    update_fraction: 3_338_477,
                },
                prague: BlobParameters {
                    target: 6,
                    max: 9,
                    update_fraction: 5_007_716,
                },
            },
        }
    }
}

#[derive(Clone, Copy, TreeHash)]
struct ForkActivation {
    enabled: bool,
    activation: u64,
}

#[derive(Clone, TreeHash)]
struct ForkBlocks {
    homestead: ForkActivation,
    dao: ForkActivation,
    eip150: ForkActivation,
    eip155: ForkActivation,
    eip158: ForkActivation,
    byzantium: ForkActivation,
    constantinople: ForkActivation,
    petersburg: ForkActivation,
    istanbul: ForkActivation,
    muir_glacier: ForkActivation,
    berlin: ForkActivation,
    london: ForkActivation,
    arrow_glacier: ForkActivation,
    gray_glacier: ForkActivation,
    merge_netsplit: ForkActivation,
}

#[derive(Clone, TreeHash)]
struct ForkTimes {
    shanghai: ForkActivation,
    cancun: ForkActivation,
    prague: ForkActivation,
    osaka: ForkActivation,
    bpo1: ForkActivation,
    bpo2: ForkActivation,
    bpo3: ForkActivation,
    bpo4: ForkActivation,
    bpo5: ForkActivation,
    amsterdam: ForkActivation,
    bogota: ForkActivation,
    ubt: ForkActivation,
}

#[derive(Clone, TreeHash)]
struct BlobSchedule {
    cancun: BlobParameters,
    prague: BlobParameters,
}

#[derive(Clone, TreeHash)]
struct BlobParameters {
    target: u64,
    max: u64,
    update_fraction: u64,
}

impl ExecutionConfig {
    pub fn root(&self) -> [u8; 32] {
        self.tree_hash_root().0
    }

    pub fn is_amsterdam_at_genesis(&self) -> bool {
        self.fork_times.amsterdam.enabled
            && self.fork_times.amsterdam.activation == 0
            && !self.fork_times.bogota.enabled
            && !self.fork_times.ubt.enabled
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::Value;
    use tree_hash::Hash256;

    #[test]
    fn execution_configuration_commitment() {
        let manifest: Value =
            serde_json::from_str(include_str!("../../../spec/genesis/manifest.json")).unwrap();
        let commitments: Value =
            serde_json::from_str(include_str!("../../../spec/genesis/commitments.json")).unwrap();
        let vector: Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/execution-config.json"
        ))
        .unwrap();
        let hash = |v: &Value| serde_json::from_value::<Hash256>(v.clone()).unwrap();
        assert_eq!(manifest["ProtocolVersion"], ProtocolVersion::V1.0);
        let version: ProtocolVersion =
            serde_json::from_value(manifest["ProtocolVersion"].clone()).unwrap();
        let compute = |config: &ExecutionConfig| {
            let root = config.tree_hash_root();
            let fields = [
                hash(&manifest["Instance"]),
                version.0.tree_hash_root(),
                Hash256::ZERO,
                Hash256::ZERO,
                manifest["ChainID"].as_u64().unwrap().tree_hash_root(),
                hash(&commitments["ConsensusStateRoot"]),
                hash(&commitments["ExecutionBlockHash"]),
                root,
            ];
            let bytes: Vec<_> = fields.iter().flat_map(|v| v.0).collect();
            let header = tree_hash::merkle_root(&bytes, fields.len());
            let genesis = GenesisHeader {
                network_instance_id: fields[0].0,
                protocol_version: version,
                h: 0,
                e: 0,
                chain_id: manifest["ChainID"].as_u64().unwrap(),
                consensus_state_root: fields[5].0,
                execution_block_hash: fields[6].0,
                execution_config_root: root.0,
            };
            assert_eq!(ssz::Encode::as_ssz_bytes(&genesis).len(), 156);
            assert_eq!(genesis.tree_hash_root(), header);
            (
                root,
                Hash256::from(derive_block_id(HeaderRoot(Hash(header.0))).0.0),
            )
        };
        let mut config = version.rules().unwrap().execution_config.clone();
        let (root, block) = compute(&config);
        assert_eq!(root, hash(&vector["ExecutionConfigRoot"]));
        assert_eq!(block, hash(&vector["GenesisBlockID"]));
        assert_eq!(block, hash(&commitments["GenesisBlockID"]));
        config.fork_times.bogota = ForkActivation {
            enabled: true,
            activation: vector["FutureBogotaTime"].as_u64().unwrap(),
        };
        let (root, block) = compute(&config);
        assert_eq!(root, hash(&vector["FutureExecutionConfigRoot"]));
        assert_eq!(block, hash(&vector["FutureGenesisBlockID"]));
    }
}
