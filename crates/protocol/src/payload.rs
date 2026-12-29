use crate::{Hash, keccak256};

pub const CANDIDATE_OBJECT: u16 = 1;
pub const NATIVE_SSZ: u16 = 1;

#[derive(
    ssz_derive::Decode,
    ssz_derive::Encode,
    tree_hash_derive::TreeHash,
    Debug,
    Clone,
    Copy,
    PartialEq,
    Eq,
)]
pub struct ObjectDescriptor {
    pub object_type: u16,
    pub codec_version: u16,
    pub original_length: u64,
    pub original_hash: [u8; 32],
}

pub(crate) fn domain(label: &[u8]) -> [u8; 32] {
    let mut bytes = [0; 32];
    bytes[..label.len()].copy_from_slice(label);
    bytes
}

impl ObjectDescriptor {
    pub fn new(object_type: u16, codec_version: u16, original: &[u8]) -> Self {
        Self {
            object_type,
            codec_version,
            original_length: original.len() as u64,
            original_hash: {
                let mut hash = alloy_primitives::Keccak256::new();
                hash.update(domain(b"METIS_OBJECT"));
                hash.update(original);
                hash.finalize().0
            },
        }
    }

    pub(crate) fn candidate(original: &[u8]) -> Self {
        Self::new(CANDIDATE_OBJECT, NATIVE_SSZ, original)
    }

    pub(crate) fn is_candidate(&self, max_bytes: u64) -> bool {
        self.object_type == CANDIDATE_OBJECT
            && self.codec_version == NATIVE_SSZ
            && (1..=max_bytes).contains(&self.original_length)
    }

    fn append(self, data: &mut Vec<u8>) {
        data.extend(self.object_type.to_le_bytes());
        data.extend(self.codec_version.to_le_bytes());
        data.extend(self.original_length.to_le_bytes());
        data.extend(self.original_hash);
    }
}

pub fn payload_commitment(
    auction: Hash,
    candidate: ObjectDescriptor,
    sidecars: &[ObjectDescriptor],
) -> Hash {
    let mut data = domain(b"METIS_PAYLOAD_INPUT").to_vec();
    data.extend(auction.0);
    candidate.append(&mut data);
    data.extend((sidecars.len() as u64).to_le_bytes());
    for descriptor in sidecars {
        descriptor.append(&mut data);
    }
    keccak256(&data)
}
