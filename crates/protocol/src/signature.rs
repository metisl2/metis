use crate::ProtocolVersion;
use alloy_rlp::RlpDecodable;
use ml_dsa::{KeyInit, KeySizeUser, MlDsa65, Signature as MlDsaSignature, Verifier, VerifyingKey};
use ssz_derive::{Decode, Encode};
use ssz_types::{
    VariableList,
    typenum::{U8192, U65536, Unsigned},
};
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

pub struct SignaturePolicy(&'static [u16]);

pub fn public_key_size(algorithm: u16) -> Option<usize> {
    match algorithm {
        ML_DSA_65_ALGORITHM => Some(VerifyingKey::<MlDsa65>::key_size()),
        _ => None,
    }
}

impl SignaturePolicy {
    pub fn signing(version: ProtocolVersion) -> anyhow::Result<Self> {
        Ok(Self(version.rules()?.signing_algorithms))
    }

    pub fn enrollment(version: ProtocolVersion) -> anyhow::Result<Self> {
        Ok(Self(version.rules()?.enrollment_algorithms))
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
        self.parse(key).is_some_and(|key| key.verify(digest, raw))
    }

    /// The expanded key, if the policy allows its algorithm and it is valid.
    /// Expanding costs more than a verification: a caller that sees a key
    /// again keeps it.
    pub(crate) fn parse(&self, key: &SigningKey) -> Option<ParsedKey> {
        if !self.allows(key.algorithm) {
            return None;
        }
        match key.algorithm {
            ML_DSA_65_ALGORITHM => parse_ml_dsa_65(&key.public_key).map(ParsedKey),
            _ => None,
        }
    }
}

/// A native public key ready to verify with.
pub(crate) struct ParsedKey(VerifyingKey<MlDsa65>);

impl ParsedKey {
    pub(crate) fn verify(&self, digest: &[u8; 32], raw: &[u8]) -> bool {
        verify_ml_dsa_65(&self.0, digest, raw)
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
    fn native_signature_spec() -> anyhow::Result<()> {
        let spec: serde_json::Value =
            serde_json::from_str(include_str!("../../../spec/protocol/signatures.json"))?;
        let algorithm = &spec["algorithms"][ML_DSA_65_ALGORITHM.to_string()];
        let signature_bytes = size_of::<ml_dsa::EncodedSignature<MlDsa65>>();
        assert_eq!(
            algorithm["publicKeyBytes"],
            public_key_size(ML_DSA_65_ALGORITHM).unwrap()
        );
        assert_eq!(algorithm["signatureBytes"], signature_bytes);
        assert_eq!(algorithm["proofOfPossessionBytes"], signature_bytes);
        let version = ProtocolVersion::V1;
        assert_eq!(
            spec["versions"][version.0.to_string()],
            serde_json::json!({
                "signingAlgorithms": SignaturePolicy::signing(version)?.0,
                "enrollmentAlgorithms": SignaturePolicy::enrollment(version)?.0,
            })
        );
        Ok(())
    }

    #[test]
    fn historical_signers_survive_enrollment_retirement() -> anyhow::Result<()> {
        let record = crate::normal::ReplayRecord::decode_canonical(include_bytes!(
            "../../../spec/testvectors/normal.ssz"
        ))?;
        let original = SignaturePolicy::signing(record.body.context.protocol_version)?;
        // An upgrade stops new bindings while incumbent keys keep signing.
        let signing = SignaturePolicy(&[ML_DSA_65_ALGORITHM]);
        let enrollment = SignaturePolicy(&[]);
        let statements = record.replay_inputs().auth_statements()?;
        assert_eq!(statements.len(), 2);
        for ((statement, key), signature) in statements
            .iter()
            .zip(&record.signer_keys)
            .zip(record.signatures())
        {
            let network = record.body.context.network_instance_id;
            assert_eq!(key.id(network), statement.key_id);
            assert!(original.verify(key, &statement.digest, signature));
            assert!(signing.verify(key, &statement.digest, signature));
            assert!(!enrollment.validate_public_key(
                network,
                key.algorithm,
                statement.key_id,
                &key.public_key
            ));
            let mut wrong = key.clone();
            wrong.algorithm = 0;
            assert_ne!(wrong.id(network), statement.key_id);
            assert!(!original.verify(&wrong, &statement.digest, signature));
        }
        Ok(())
    }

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
        let policy = SignaturePolicy::enrollment(
            serde_json::from_value(pop["protocolVersion"].clone()).unwrap(),
        )
        .unwrap();
        assert!(SignaturePolicy::signing(ProtocolVersion(0)).is_err());
        assert!(SignaturePolicy::enrollment(ProtocolVersion(0)).is_err());
        assert!(policy.verify(&key, &digest, &sig));
        let mut short_key = key.clone();
        short_key.public_key = VariableList::new(key.public_key[1..].to_vec()).unwrap();
        assert!(!policy.verify(&short_key, &digest, &sig));
        assert!(!SignaturePolicy(&[]).verify(&key, &digest, &sig));
        key.algorithm = 258;
        assert!(!policy.verify(&key, &digest, &sig));
        key.algorithm = ML_DSA_65_ALGORITHM;
        assert!(!policy.verify(&key, &digest, &sig[..sig.len() - 1]));
        sig[0] ^= 1;
        assert!(!policy.verify(&key, &digest, &sig));
    }
}
