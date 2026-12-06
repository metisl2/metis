use alloy_primitives::{B256, Bytes};
use alloy_rlp::{Decodable, RlpDecodable};
use serde::Deserialize;
use ssz_derive::{Decode, Encode};
use ssz_types::{
    VariableList,
    typenum::{U8192, U65536, Unsigned},
};
use std::{collections::BTreeMap, sync::LazyLock};
use tree_hash_derive::TreeHash;

pub const ML_DSA_65_ALGORITHM: u16 = 1;
pub const MAX_NATIVE_SIGNATURE_BYTES: usize = U65536::USIZE;
pub type Signature = VariableList<u8, U65536>;

#[derive(Clone, Debug, Default, PartialEq, Eq, Decode, Encode, TreeHash)]
pub struct KeyRecord {
    pub algorithm: u16,
    pub public_key: VariableList<u8, U8192>,
}

impl KeyRecord {
    pub fn id(&self, network: [u8; 32]) -> [u8; 32] {
        crate::consensus_key_id(network, self.algorithm, &self.public_key)
    }
}

impl Decodable for KeyRecord {
    fn decode(buf: &mut &[u8]) -> alloy_rlp::Result<Self> {
        #[derive(RlpDecodable)]
        struct EncodedKey {
            algorithm: u16,
            public_key: Bytes,
        }
        let record = EncodedKey::decode(buf)?;
        Ok(Self {
            algorithm: record.algorithm,
            public_key: VariableList::new(record.public_key.to_vec())
                .map_err(|_| alloy_rlp::Error::Custom("native public key exceeds envelope"))?,
        })
    }
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Algorithm {
    public_key_bytes: usize,
    signature_bytes: usize,
    proof_of_possession_bytes: usize,
}

#[derive(Deserialize)]
struct Registry {
    algorithms: BTreeMap<u16, Algorithm>,
    profiles: BTreeMap<B256, Vec<u16>>,
}

static REGISTRY: LazyLock<Registry> = LazyLock::new(|| {
    let registry: Registry =
        serde_json::from_str(include_str!("../../../protocol/signature-policy.json"))
            .expect("embedded native signature policy");
    let spec = &registry.algorithms[&ML_DSA_65_ALGORITHM];
    assert_eq!(
        (
            spec.public_key_bytes,
            spec.signature_bytes,
            spec.proof_of_possession_bytes
        ),
        (1952, 3309, 3309)
    );
    assert!(
        registry
            .profiles
            .values()
            .flatten()
            .all(|&id| id == ML_DSA_65_ALGORITHM)
    );
    registry
});

pub struct SignaturePolicy(&'static [u16]);

impl SignaturePolicy {
    pub fn for_profile(profile: [u8; 32]) -> anyhow::Result<Self> {
        let algorithms = REGISTRY
            .profiles
            .get(&B256::from(profile))
            .ok_or_else(|| anyhow::anyhow!("unknown native signature profile"))?;
        Ok(Self(algorithms))
    }

    pub fn verify(&self, key: &KeyRecord, digest: &[u8; 32], raw: &[u8]) -> bool {
        if !self.0.contains(&key.algorithm) {
            return false;
        }
        let spec = &REGISTRY.algorithms[&key.algorithm];
        if key.public_key.len() != spec.public_key_bytes || raw.len() != spec.signature_bytes {
            return false;
        }
        match key.algorithm {
            ML_DSA_65_ALGORITHM => {
                use ml_dsa::{KeyInit, MlDsa65, Signature, Verifier, VerifyingKey};
                let Ok(key) = VerifyingKey::<MlDsa65>::new_from_slice(&key.public_key) else {
                    return false;
                };
                let Ok(signature) = Signature::<MlDsa65>::try_from(raw) else {
                    return false;
                };
                key.verify(digest, &signature).is_ok()
            }
            _ => false,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_primitives::hex;
    use ssz::{Decode as _, Encode as _};
    use tree_hash::TreeHash as _;

    #[test]
    fn shared_key_record_and_proof() {
        let v: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/native-signatures.json"
        ))
        .unwrap();
        let bytes = |v: &serde_json::Value| hex::decode(v.as_str().unwrap()).unwrap();
        let record = &v["keyRecord"];
        let wire = bytes(&record["ssz"]);
        let key = KeyRecord::from_ssz_bytes(&wire).unwrap();
        assert_eq!(key.as_ssz_bytes(), wire);
        assert_eq!(
            key.id(bytes(&record["network"]).try_into().unwrap())
                .to_vec(),
            bytes(&record["keyID"])
        );
        assert_eq!(key.tree_hash_root().as_slice(), bytes(&record["root"]));
        let pop = &v["proofOfPossession"];
        let mut key = KeyRecord {
            algorithm: pop["algorithm"].as_u64().unwrap().try_into().unwrap(),
            public_key: VariableList::new(bytes(&pop["publicKey"])).unwrap(),
        };
        let digest = bytes(&pop["digest"]).try_into().unwrap();
        let mut sig = bytes(&pop["proof"]);
        let policy =
            SignaturePolicy::for_profile(bytes(&pop["profile"]).try_into().unwrap()).unwrap();
        assert!(SignaturePolicy::for_profile([0; 32]).is_err());
        assert!(policy.verify(&key, &digest, &sig));
        assert!(!SignaturePolicy(&[]).verify(&key, &digest, &sig));
        key.algorithm = 258;
        assert!(!policy.verify(&key, &digest, &sig));
        key.algorithm = ML_DSA_65_ALGORITHM;
        assert!(!policy.verify(&key, &digest, &sig[..sig.len() - 1]));
        sig[0] ^= 1;
        assert!(!policy.verify(&key, &digest, &sig));
    }
}
