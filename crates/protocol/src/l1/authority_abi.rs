//! The words of the L1 authority that hash it, as `Prover` reads
//! them. Derived from the parsed network file, so the hash follows the
//! fields the replay reads and nothing else.

use super::{Authority, blob_forks};
use alloy_primitives::{B256, keccak256};
use alloy_sol_types::SolValue;
use serde_json::Value;

/// Domain tag of [`authority_hash`], as in `Prover`.
pub const L1_AUTHORITY_TAG: &[u8] = b"METIS_L1_AUTHORITY_V1";

alloy_sol_types::sol! {
    /// One fork of [`AuthorityWords`]: `L1BlobFork` of `Prover`.
    struct BlobForkWords {
        bool hasTime;
        uint64 time;
        bool hasSchedule;
        uint64 max;
        uint64 baseFeeUpdateFraction;
    }

    /// The words [`authority_hash`] hashes, as [`authority_words`] gives
    /// them: the tag and `L1Authority` of `Prover`.
    struct AuthorityWords {
        bytes32 tag;
        uint8 preset;
        uint64 chainId;
        bytes32 executionGenesis;
        uint64 genesisTime;
        bytes32 genesisValidatorsRoot;
        uint64 slotSeconds;
        bytes32 checkpoint;
        bytes4 forkVersion;
        bool hasOsaka;
        uint64 osakaTime;
        bool hasAmsterdam;
        uint64 amsterdamTime;
        BlobForkWords[7] blobForks;
    }
}

/// The hash of an L1 authority:
/// `keccak256` over the ABI encoding of the tag and the fields the replay
/// reads, 48 words, an absent value as a zero word. `l1AuthorityHash` of
/// `Prover` computes the same.
///
/// It is of the parsed authority, so the fields of `authority.json` that the
/// replay does not read, the order of its keys and its spacing do not change
/// it.
pub fn authority_hash(a: &Authority) -> B256 {
    keccak256(authority_words(a).abi_encode())
}

/// The words of `a` that [`authority_hash`] hashes, read from its network
/// file. The file is parsed, so every value it must have is present and valid;
/// an absent optional value is zero with its flag false.
pub fn authority_words(a: &Authority) -> AuthorityWords {
    let v = a.as_json();
    let chain = &v["chain"];
    let light = &v["lightClient"];
    let beacon = &v["beaconGenesis"];
    AuthorityWords {
        tag: keccak256(L1_AUTHORITY_TAG),
        preset: if v.get("preset").and_then(Value::as_str) == Some("minimal") {
            1
        } else {
            0
        },
        chainId: json_u64(&chain["chainId"]),
        executionGenesis: json_b256(&v["genesis"]),
        genesisTime: json_u64(&beacon["genesis_time"]),
        genesisValidatorsRoot: json_b256(&beacon["genesis_validators_root"]),
        slotSeconds: json_u64(&v["slotSeconds"]),
        checkpoint: json_b256(&light["Checkpoint"]),
        forkVersion: json_fork(&light["ForkVersion"]),
        hasOsaka: !chain["osakaTime"].is_null(),
        osakaTime: json_u64(&chain["osakaTime"]),
        hasAmsterdam: !chain["amsterdamTime"].is_null(),
        amsterdamTime: json_u64(&chain["amsterdamTime"]),
        blobForks: blob_forks()
            .map(|(time, name)| blob_fork(chain, time, name))
            .collect::<Vec<_>>()
            .try_into()
            .unwrap_or_else(|v: Vec<BlobForkWords>| panic!("{} blob forks", v.len())),
    }
}

fn blob_fork(chain: &Value, time: &str, name: &str) -> BlobForkWords {
    let schedule = &chain["blobSchedule"][name];
    BlobForkWords {
        hasTime: !chain[time].is_null(),
        time: json_u64(&chain[time]),
        hasSchedule: !schedule.is_null(),
        max: json_u64(&schedule["max"]),
        baseFeeUpdateFraction: json_u64(&schedule["baseFeeUpdateFraction"]),
    }
}

/// A number written as a JSON number or a decimal string; zero when absent.
fn json_u64(v: &Value) -> u64 {
    v.as_u64()
        .or_else(|| v.as_str().and_then(|s| s.parse().ok()))
        .unwrap_or_default()
}

/// A 32-byte hexadecimal string; zero when absent.
fn json_b256(v: &Value) -> B256 {
    v.as_str().and_then(|s| s.parse().ok()).unwrap_or_default()
}

/// A 4-byte hexadecimal fork version; zero when absent.
fn json_fork(v: &Value) -> alloy_primitives::FixedBytes<4> {
    v.as_str().and_then(|s| s.parse().ok()).unwrap_or_default()
}
