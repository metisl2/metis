use alloy_primitives::hex;
use serde::Deserialize;
use ssz::{Decode, DecodeError};
use std::fmt::Debug;

#[derive(Deserialize)]
pub struct InvalidWire {
    ssz: String,
    reason: String,
}

impl InvalidWire {
    pub fn check<T: Decode + Debug>(&self, name: &str) {
        let wire = hex::decode(&self.ssz).unwrap();
        let error = T::from_ssz_bytes(&wire).unwrap_err();
        let reason = match &error {
            DecodeError::InvalidLengthPrefix { len, expected }
            | DecodeError::InvalidByteLength { len, expected }
                if len < expected =>
            {
                "truncated"
            }
            DecodeError::InvalidByteLength { len, expected: 0 } if *len > 0 => "trailing",
            DecodeError::OffsetIntoFixedPortion(_)
            | DecodeError::OffsetSkipsVariableBytes(_)
            | DecodeError::OffsetOutOfBounds(_) => "offset",
            DecodeError::OutOfBoundsByte { i: 0 } => "missing_selector",
            DecodeError::UnionSelectorInvalid(_) => "unknown_selector",
            DecodeError::BytesInvalid(message)
                if message.starts_with("VariableList of ")
                    && message.ends_with(" exceeds maximum of 65536") =>
            {
                "signature_limit"
            }
            _ => panic!("{name}: unexpected {error:?}"),
        };
        assert_eq!(reason, self.reason, "{name}: {error:?}");
    }
}
