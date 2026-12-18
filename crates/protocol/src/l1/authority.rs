//! The L1 authority of a network: the Ethereum whose finalized history its L1
//! sources are. Read from `authority.json`; only the fields this crate uses
//! are kept, so two files that differ elsewhere are the same authority.
use alloy_primitives::hex;
use serde::{Deserialize, Deserializer, Serialize, Serializer, de::Error};

/// Bytes of a fixed length, in JSON as hex after one `0x`: written in
/// lowercase, read in either case.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Hex<const N: usize>(pub [u8; N]);

impl<const N: usize> Serialize for Hex<N> {
    fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        s.collect_str(&format_args!("0x{}", hex::encode(self.0)))
    }
}

impl<'de, const N: usize> Deserialize<'de> for Hex<N> {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        let text = String::deserialize(d)?;
        let digits = text
            .strip_prefix("0x")
            .ok_or_else(|| D::Error::custom("hex prefix"))?;
        let bytes: [u8; N] = hex::decode(digits)
            .map_err(D::Error::custom)?
            .try_into()
            .map_err(|_| D::Error::custom("wrong field length"))?;
        Ok(Self(bytes))
    }
}

/// An integer the Beacon API writes as a decimal string.
mod decimal {
    use serde::{Deserialize, Deserializer, Serializer, de::Error};

    pub fn serialize<S: Serializer>(v: &u64, s: S) -> Result<S::Ok, S::Error> {
        s.collect_str(v)
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(d: D) -> Result<u64, D::Error> {
        String::deserialize(d)?.parse().map_err(D::Error::custom)
    }
}

/// Beacon preset of the authority's L1. A file without one is mainnet.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum BeaconPreset {
    #[default]
    Mainnet,
    Minimal,
}

/// The fields of `authority.json` this crate reads.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Authority {
    #[serde(default)]
    pub preset: BeaconPreset,
    pub chain: Chain,
    /// Hash of the execution Genesis block.
    pub genesis: Hex<32>,
    pub beacon_genesis: BeaconGenesis,
    pub slot_seconds: u64,
    #[serde(with = "decimal")]
    pub fulu_epoch: u64,
    /// `u64::MAX` if Gloas is not scheduled.
    #[serde(with = "decimal")]
    pub gloas_epoch: u64,
    pub light_client: LightClient,
}

/// Execution chain configuration: the chain ID and the fork times and blob
/// schedules that decide a header's fork and blob base fee.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Chain {
    pub chain_id: u64,
    pub cancun_time: Option<u64>,
    pub prague_time: Option<u64>,
    pub osaka_time: Option<u64>,
    pub bpo1_time: Option<u64>,
    pub bpo2_time: Option<u64>,
    pub bpo3_time: Option<u64>,
    pub bpo4_time: Option<u64>,
    pub bpo5_time: Option<u64>,
    pub amsterdam_time: Option<u64>,
    #[serde(default)]
    pub blob_schedule: BlobSchedules,
}

/// The blob schedule of each fork that has one, by the fork's name.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct BlobSchedules {
    pub cancun: Option<BlobSchedule>,
    pub prague: Option<BlobSchedule>,
    pub bpo1: Option<BlobSchedule>,
    pub bpo2: Option<BlobSchedule>,
    pub bpo3: Option<BlobSchedule>,
    pub bpo4: Option<BlobSchedule>,
    pub bpo5: Option<BlobSchedule>,
}

/// Most blobs of a block and the blob base fee update fraction of one fork.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct BlobSchedule {
    pub max: u64,
    pub base_fee_update_fraction: u64,
}

/// Number of forks that can carry a blob schedule.
pub const BLOB_FORKS: usize = 7;

impl Chain {
    /// The activation time and blob schedule of each fork that can carry
    /// one, in activation order: Cancun, Prague, BPO1 to BPO5.
    pub fn blob_forks(&self) -> [(Option<u64>, Option<BlobSchedule>); BLOB_FORKS] {
        let s = &self.blob_schedule;
        [
            (self.cancun_time, s.cancun),
            (self.prague_time, s.prague),
            (self.bpo1_time, s.bpo1),
            (self.bpo2_time, s.bpo2),
            (self.bpo3_time, s.bpo3),
            (self.bpo4_time, s.bpo4),
            (self.bpo5_time, s.bpo5),
        ]
    }
}

/// The Beacon Genesis the light client's signing domain is derived from.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct BeaconGenesis {
    #[serde(with = "decimal")]
    pub genesis_time: u64,
    pub genesis_validators_root: Hex<32>,
}

/// The light client's trusted checkpoint and the fork versions it signs under.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct LightClient {
    pub checkpoint: Hex<32>,
    pub fork_version: Hex<4>,
    pub gloas_version: Option<Hex<4>>,
}
