//! Native role-state commitments.

/// Hash canonical bytes for Metis custom commitments.
pub fn keccak256(input: &[u8]) -> Hash {
    Hash(alloy_primitives::keccak256(input).0)
}

/// Bytes as the `native_keccak256_parts` hook takes them.
#[repr(C)]
pub struct KeccakPart {
    pub data: *const u8,
    pub len: usize,
}

#[cfg(feature = "native-keccak-parts")]
unsafe extern "C" {
    fn native_keccak256_parts(parts: *const KeccakPart, count: usize, output: *mut u8);
}

/// Keccak-256 of the concatenation of `parts`, without writing it out first. A
/// Guest pays for every copy of a large input, and hashes it on a precompile
/// that takes it whole: alloy's incremental hasher runs in software there.
pub fn keccak256_parts(parts: &[&[u8]]) -> Hash {
    #[cfg(feature = "native-keccak-parts")]
    {
        let parts: Vec<_> = parts
            .iter()
            .map(|part| KeccakPart {
                data: part.as_ptr(),
                len: part.len(),
            })
            .collect();
        let mut output = [0; 32];
        // SAFETY: the hook reads `count` parts, each borrowed for this call,
        // and writes 32 bytes.
        unsafe { native_keccak256_parts(parts.as_ptr(), parts.len(), output.as_mut_ptr()) };
        Hash(output)
    }
    #[cfg(not(feature = "native-keccak-parts"))]
    {
        let mut hasher = alloy_primitives::Keccak256::new();
        for part in parts {
            hasher.update(part);
        }
        Hash(hasher.finalize().0)
    }
}

/// A digest in its original byte order.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, serde::Serialize, serde::Deserialize)]
pub struct Hash(pub [u8; 32]);

impl TryFrom<&[u8]> for Hash {
    type Error = std::array::TryFromSliceError;

    fn try_from(bytes: &[u8]) -> Result<Self, Self::Error> {
        Ok(Self(bytes.try_into()?))
    }
}

/// Supplied independently before Genesis roots are built.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, serde::Serialize, serde::Deserialize)]
pub struct NetworkInstanceID(pub Hash);

pub const MAX_PUBLIC_KEY_BYTES: usize = 8192;

pub const MAX_SEQUENCERS: usize = 64;
pub const MAX_BOND_BOOST_BPS: u64 = 2_000;

#[derive(Debug, PartialEq, Eq, Clone, Copy, serde::Serialize, serde::Deserialize)]
pub struct ConsensusStateRoot(pub Hash);

pub mod namespace {
    pub const KEY_RECORD: u16 = 22;
    pub const PENDING_KEY: u16 = 23;
    pub const PENDING_CREATION_BY_APPLICANT: u16 = 24;
    pub const PENDING_ROTATION_BY_SEQUENCER: u16 = 25;
    pub const PENDING_VALIDATOR_KEY: u16 = 26;
    pub const PENDING_KEY_COUNT: u16 = 27;
    pub const PENDING_KEY_SEQUENCES: u16 = 28;
    pub const EXECUTION: u16 = 29;
    pub const SEQUENCER_BY_KEY_ID: u16 = 31;
    pub const REGISTERED: u16 = 32;
    pub const VALIDATOR: u16 = 3;
    pub const IDENTITY: u16 = 4;
    pub const BOND: u16 = 5;
    pub const AUCTION: u16 = 6;
    pub const CUSTODY: u16 = 7;
    pub const QUEUE: u16 = 8;
    pub const L1_ANCHOR: u16 = 9;
    pub const LAST_INDEX: u16 = 10;
    pub const DISCIPLINE: u16 = 11;
    pub const NOMINATION: u16 = 12;
    pub const HEAP_SIZE: u16 = 13;
    pub const HUB_CONSUMPTION: u16 = 14;
    pub const ECONOMICS: u16 = 15;
    pub const DA: u16 = 16;
    pub const OUTBOX: u16 = 21;
}

pub fn state_path(network: NetworkInstanceID, namespace: u16, key: &[u8]) -> [u8; 32] {
    smt::hash(
        b"METIS_STATE_KEY",
        &[&network.0.0, &namespace.to_le_bytes(), key],
    )
}

pub mod frontier;
pub mod qualification;
mod smt;
