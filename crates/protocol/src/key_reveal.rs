use crate::signature::{parse_ml_dsa_65, verify_ml_dsa_65};
use crate::{SignaturePolicy, consensus_key_id, keccak256, payload::domain};
use anyhow::{Result, ensure};
use ssz_derive::{Decode, Encode};
use ssz_types::{
    VariableList,
    typenum::{U8192, U65536, Unsigned},
};
use tree_hash_derive::TreeHash;

pub const MAX_KEY_REVEALS_PER_CANDIDATE: u8 = 16;
pub const KEY_REVEAL_POP_SIGNING: u8 = 6;

#[derive(Clone, Debug, Eq, PartialEq, Decode, Encode, TreeHash)]
pub struct KeyRevealCommitment {
    pub sequence: u64,
    pub algorithm: u16,
    pub key_id: [u8; 32],
    pub pop_commitment: [u8; 32],
}

#[derive(Clone, Debug, Decode, Encode)]
pub struct KeyRevealSidecar {
    pub reveal: KeyRevealCommitment,
    pub public_key: VariableList<u8, U8192>,
    pub proof: VariableList<u8, U65536>,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[repr(u8)]
pub enum KeyRevealOutcome {
    Valid = 1,
    InvalidPublicKey = 2,
    InvalidPoP = 3,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[repr(u8)]
pub enum KeyRevealFaultStage {
    Sequence = 1,
    Cursor = 2,
    Status = 3,
    KeyId = 4,
    Algorithm = 5,
    PublicKey = 6,
    PoP = 7,
}

#[derive(Clone, Debug, Eq, PartialEq, Decode, Encode, TreeHash)]
pub struct KeyRevealFaultLocator {
    pub index: u8,
    pub stage: u8,
}

impl KeyRevealFaultLocator {
    pub fn valid(&self) -> bool {
        self.index < MAX_KEY_REVEALS_PER_CANDIDATE
            && (KeyRevealFaultStage::Sequence as u8..=KeyRevealFaultStage::PoP as u8)
                .contains(&self.stage)
    }
}

/// A matching commitment can bind even an empty or malformed signature.
pub fn key_reveal_pop_commitment(proof: &[u8]) -> Result<[u8; 32]> {
    ensure!(
        proof.len() <= U65536::USIZE,
        "key reveal preimage unavailable"
    );
    let size = u32::try_from(proof.len())?.to_le_bytes();
    Ok(keccak256(&[&domain(b"METIS_KEY_REVEAL_POP")[..], &size, proof].concat()).0)
}

impl SignaturePolicy {
    /// The authenticated request and enrollment policy determine the digest and
    /// algorithm. Only matching preimages can establish a negative result.
    pub fn verify_key_reveal_witness(
        &self,
        network: [u8; 32],
        reveal: &KeyRevealCommitment,
        digest: &[u8; 32],
        sidecar: Option<&KeyRevealSidecar>,
    ) -> Result<KeyRevealOutcome> {
        ensure!(
            self.allows(reveal.algorithm),
            "unsupported native signature algorithm"
        );
        let sidecar = sidecar.ok_or_else(|| anyhow::anyhow!("key reveal preimage unavailable"))?;
        ensure!(
            sidecar.reveal == *reveal
                && consensus_key_id(network, reveal.algorithm, &sidecar.public_key)
                    == reveal.key_id,
            "key reveal preimage unavailable"
        );
        let Some(key) = parse_ml_dsa_65(&sidecar.public_key) else {
            return Ok(KeyRevealOutcome::InvalidPublicKey);
        };
        ensure!(
            key_reveal_pop_commitment(&sidecar.proof)? == reveal.pop_commitment,
            "key reveal preimage unavailable"
        );
        Ok(if verify_ml_dsa_65(&key, digest, &sidecar.proof) {
            KeyRevealOutcome::Valid
        } else {
            KeyRevealOutcome::InvalidPoP
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_primitives::hex;
    use sha2::{Digest, Sha256};
    use ssz::{Decode, Encode};
    use ssz_types::typenum::U16;

    #[test]
    fn key_reveal_sidecar_wire_limits() {
        // Construct the offsets independently of the SSZ encoder.
        let wire = |key: u32, proof: u32, payload: usize| {
            let mut bytes = vec![0; 74];
            bytes.extend(key.to_le_bytes());
            bytes.extend(proof.to_le_bytes());
            bytes.resize(82 + payload, 0);
            bytes
        };
        let max = wire(82, 82 + 8192, 8192 + 65536);
        let decoded = KeyRevealSidecar::from_ssz_bytes(&max).unwrap();
        assert_eq!(decoded.public_key.len(), 8192);
        assert_eq!(decoded.proof.len(), 65536);
        assert_eq!(decoded.as_ssz_bytes(), max);
        for (key, proof, payload) in [
            (82, 82 + 8193, 8193 + 1),
            (82, 83, 1 + 65537),
            (81, 83, 3),
            (83, 83, 3),
            (82, 81, 3),
            (82, 86, 3),
        ] {
            assert!(KeyRevealSidecar::from_ssz_bytes(&wire(key, proof, payload)).is_err());
        }
    }

    #[test]
    fn shared_key_reveal_commitment() {
        let vector: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/requests/key-reveal-commitment.json"
        ))
        .unwrap();
        let native: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/native-signatures.json"
        ))
        .unwrap();
        let bytes = |v: &serde_json::Value| hex::decode(v.as_str().unwrap()).unwrap();
        let pop = &native["proofOfPossession"];
        let network = bytes(&vector["network"]).try_into().unwrap();
        let digest = bytes(&pop["digest"]).try_into().unwrap();
        let policy = SignaturePolicy::enrollment(
            serde_json::from_value(pop["protocolVersion"].clone()).unwrap(),
        )
        .unwrap();
        let public_key = VariableList::new(bytes(&pop["publicKey"])).unwrap();
        let proof = VariableList::new(bytes(&pop["proof"])).unwrap();
        let algorithm = pop["algorithm"].as_u64().unwrap().try_into().unwrap();
        let reveal = KeyRevealCommitment {
            sequence: 0x0807060504030201,
            algorithm,
            key_id: consensus_key_id(network, algorithm, &public_key),
            pop_commitment: key_reveal_pop_commitment(&proof).unwrap(),
        };
        assert_eq!(reveal.key_id.as_slice(), bytes(&vector["keyID"]));
        assert_eq!(
            reveal.pop_commitment.as_slice(),
            bytes(&vector["popCommitment"])
        );
        assert_eq!(
            key_reveal_pop_commitment(&[]).unwrap().as_slice(),
            bytes(&vector["emptyPoPCommitment"])
        );
        assert!(key_reveal_pop_commitment(&vec![0; U65536::USIZE + 1]).is_err());

        let wire = reveal.as_ssz_bytes();
        assert_eq!(wire.len(), 74);
        assert_eq!(wire, bytes(&vector["revealSSZ"]));
        assert_eq!(KeyRevealCommitment::from_ssz_bytes(&wire).unwrap(), reveal);
        assert!(KeyRevealCommitment::from_ssz_bytes(&wire[..73]).is_err());
        assert!(KeyRevealCommitment::from_ssz_bytes(&[&wire[..], &[0]].concat()).is_err());
        for count in [0, 1, 16] {
            let list = VariableList::<_, U16>::new(vec![reveal.clone(); count]).unwrap();
            assert_eq!(list.as_ssz_bytes(), wire.repeat(count));
        }
        assert!(
            VariableList::<KeyRevealCommitment, U16>::from_ssz_bytes(&wire.repeat(17)).is_err()
        );

        let full = bytes(&vector["candidate17SSZ"]);
        assert_eq!(full.len(), 1266);
        let input = crate::normal::Input::from_ssz_bytes(&full[..1192]).unwrap();
        assert!(input.transactions.is_empty());
        assert_eq!(input.key_reveals.len(), 16);
        for (i, item) in input.key_reveals.iter().enumerate() {
            let mut expected = reveal.clone();
            expected.sequence = (i + 1) as u64;
            assert_eq!(item, &expected);
        }
        assert!(crate::normal::Input::from_ssz_bytes(&full).is_err());

        let request = [&[0x72], wire.as_slice()].concat();
        assert_eq!(
            Sha256::digest(Sha256::digest(&request)).as_slice(),
            bytes(&vector["requestsHash"])
        );
        let locator = KeyRevealFaultLocator {
            index: 15,
            stage: KeyRevealFaultStage::PoP as u8,
        };
        assert!(locator.valid());
        assert_eq!(locator.as_ssz_bytes(), bytes(&vector["faultLocatorSSZ"]));
        for (index, stage) in [(0, 0), (16, 1), (0, 8)] {
            assert!(!KeyRevealFaultLocator { index, stage }.valid());
        }

        let sidecar = KeyRevealSidecar {
            reveal: reveal.clone(),
            public_key,
            proof,
        };
        let encoded = sidecar.as_ssz_bytes();
        assert!(encoded.starts_with(&bytes(&vector["sidecarHeaderSSZ"])));
        assert_eq!(
            Sha256::digest(&encoded).as_slice(),
            bytes(&vector["sidecarSHA256"])
        );
        let sidecar = KeyRevealSidecar::from_ssz_bytes(&encoded).unwrap();
        assert_eq!(
            policy
                .verify_key_reveal_witness(network, &reveal, &digest, Some(&sidecar))
                .unwrap(),
            KeyRevealOutcome::Valid
        );
        assert!(
            policy
                .verify_key_reveal_witness(network, &reveal, &digest, None)
                .is_err()
        );

        let mut substituted = sidecar.clone();
        substituted.proof[0] ^= 1;
        assert!(
            policy
                .verify_key_reveal_witness(network, &reveal, &digest, Some(&substituted))
                .is_err()
        );
        for proof in [substituted.proof, VariableList::default()] {
            let mut bad_pop = sidecar.clone();
            bad_pop.proof = proof;
            bad_pop.reveal.pop_commitment = key_reveal_pop_commitment(&bad_pop.proof).unwrap();
            assert_eq!(
                policy
                    .verify_key_reveal_witness(network, &bad_pop.reveal, &digest, Some(&bad_pop))
                    .unwrap(),
                KeyRevealOutcome::InvalidPoP
            );
        }

        let mut bad_key = sidecar.clone();
        bad_key.public_key = VariableList::default();
        bad_key.proof = VariableList::default();
        assert!(
            policy
                .verify_key_reveal_witness(network, &reveal, &digest, Some(&bad_key))
                .is_err()
        );
        bad_key.reveal.key_id = consensus_key_id(network, algorithm, &bad_key.public_key);
        assert_eq!(
            policy
                .verify_key_reveal_witness(network, &bad_key.reveal, &digest, Some(&bad_key))
                .unwrap(),
            KeyRevealOutcome::InvalidPublicKey
        );
    }
}
