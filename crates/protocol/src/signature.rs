use alloy_primitives::B256;
use alloy_rlp::RlpDecodable;
use ml_dsa::{KeyInit, MlDsa65, Signature as MlDsaSignature, Verifier, VerifyingKey};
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

#[derive(Clone, Debug, Default, PartialEq, Eq, Decode, Encode, RlpDecodable, TreeHash)]
pub struct KeyRecord {
    pub algorithm: u16,
    pub key_id: [u8; 32],
}

#[derive(Clone, Debug, Decode, Encode)]
pub struct SigningKey {
    pub algorithm: u16,
    pub public_key: VariableList<u8, U8192>,
}

impl SigningKey {
    pub fn id(&self, network: [u8; 32]) -> [u8; 32] {
        crate::consensus_key_id(network, self.algorithm, &self.public_key)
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

pub fn public_key_size(algorithm: u16) -> Option<usize> {
    REGISTRY
        .algorithms
        .get(&algorithm)
        .map(|spec| spec.public_key_bytes)
}

impl SignaturePolicy {
    pub fn for_profile(profile: [u8; 32]) -> anyhow::Result<Self> {
        let algorithms = REGISTRY
            .profiles
            .get(&B256::from(profile))
            .ok_or_else(|| anyhow::anyhow!("unknown native signature profile"))?;
        Ok(Self(algorithms))
    }

    pub fn allows(&self, algorithm: u16) -> bool {
        self.0.contains(&algorithm)
    }

    pub fn validate_public_key(
        &self,
        network: [u8; 32],
        algorithm: u16,
        id: [u8; 32],
        raw: &[u8],
    ) -> bool {
        self.allows(algorithm)
            && algorithm == ML_DSA_65_ALGORITHM
            && parse_ml_dsa_65(raw).is_some()
            && crate::consensus_key_id(network, algorithm, raw) == id
    }

    pub fn verify(&self, key: &SigningKey, digest: &[u8; 32], raw: &[u8]) -> bool {
        if !self.allows(key.algorithm) {
            return false;
        }
        let spec = &REGISTRY.algorithms[&key.algorithm];
        if key.public_key.len() != spec.public_key_bytes || raw.len() != spec.signature_bytes {
            return false;
        }
        match key.algorithm {
            ML_DSA_65_ALGORITHM => parse_ml_dsa_65(&key.public_key)
                .is_some_and(|key| verify_ml_dsa_65(&key, digest, raw)),
            _ => false,
        }
    }
}

pub(crate) fn parse_ml_dsa_65(raw: &[u8]) -> Option<VerifyingKey<MlDsa65>> {
    VerifyingKey::<MlDsa65>::new_from_slice(raw).ok()
}

pub(crate) fn verify_ml_dsa_65(key: &VerifyingKey<MlDsa65>, digest: &[u8; 32], raw: &[u8]) -> bool {
    MlDsaSignature::<MlDsa65>::try_from(raw).is_ok_and(|sig| key.verify(digest, &sig).is_ok())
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
        assert_eq!(key.key_id.to_vec(), bytes(&record["keyID"]));
        assert_eq!(key.tree_hash_root().as_slice(), bytes(&record["root"]));
        let pop = &v["proofOfPossession"];
        let mut key = SigningKey {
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
