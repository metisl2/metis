//! Development-profile meter for transactions authenticated by an execution header.
use alloy_consensus::{Transaction, TxEnvelope};
use alloy_eips::eip2718::Decodable2718;
use alloy_primitives::{Address, B256, U256};
use anyhow::Result;

pub const KEY_REVEAL_DA_GAS: u64 = 2176;

pub fn key_reveal_fee(price: U256) -> Option<U256> {
    price.checked_mul(U256::from(KEY_REVEAL_DA_GAS))
}

pub fn meter(raw: &[u8]) -> Result<u64> {
    meter_envelope(&TxEnvelope::decode_2718_exact(raw)?)
}

pub fn meter_envelope(tx: &TxEnvelope) -> Result<u64> {
    const ENVELOPE_UNITS: u64 = 128;
    const ADDRESS_UNITS: u64 = Address::len_bytes() as u64;
    const STORAGE_KEY_UNITS: u64 = B256::len_bytes() as u64;
    const AUTHORIZATION_UNITS: u64 = U256::BYTES as u64 + ADDRESS_UNITS + 8 + 65;

    match tx {
        TxEnvelope::Legacy(_)
        | TxEnvelope::Eip2930(_)
        | TxEnvelope::Eip1559(_)
        | TxEnvelope::Eip7702(_) => {}
        _ => anyhow::bail!("unsupported transaction type"),
    }
    let mut units = ENVELOPE_UNITS + tx.input().len() as u64;
    if let Some(list) = tx.access_list() {
        for entry in &list.0 {
            units += ADDRESS_UNITS + STORAGE_KEY_UNITS * entry.storage_keys.len() as u64;
        }
    }
    if let Some(authorizations) = tx.authorization_list() {
        units += AUTHORIZATION_UNITS * authorizations.len() as u64;
    }
    Ok(units)
}

pub fn price(
    execution: &num_bigint::BigUint,
    blob: &num_bigint::BigUint,
    weights: [u64; 2],
    rate: u64,
    minimum: u64,
    maximum: u64,
) -> num_bigint::BigUint {
    let weighted = (execution * weights[1] + blob * weights[0]) * rate;
    let scale = 1_000_000_000_000u64;
    ((weighted + scale - 1u64) / scale).clamp(minimum.into(), maximum.into())
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_consensus::{Signed, TxEip4844};
    use alloy_eips::eip2718::Encodable2718;
    use alloy_primitives::{Signature, hex};
    use serde_json::Value;

    #[test]
    fn key_reveal_fee_uses_wei_and_rejects_overflow() {
        assert_eq!(key_reveal_fee(U256::ZERO), Some(U256::ZERO));
        assert_eq!(key_reveal_fee(U256::from(3)), Some(U256::from(6528)));
        let limit = U256::MAX / U256::from(2176);
        assert!(key_reveal_fee(limit).is_some());
        assert!(key_reveal_fee(limit + U256::from(1)).is_none());
    }
    #[test]
    fn fee_vectors() {
        let vectors: Value =
            serde_json::from_str(include_str!("../../../spec/testvectors/da-fees.json")).unwrap();
        for c in vectors["meter"].as_array().unwrap() {
            let raw =
                hex::decode(c["envelope"].as_str().unwrap().strip_prefix("0x").unwrap()).unwrap();
            assert_eq!(meter(&raw).unwrap(), c["units"].as_u64().unwrap());
            let envelope = TxEnvelope::decode_2718_exact(&raw).unwrap();
            assert_eq!(
                meter_envelope(&envelope).unwrap(),
                c["units"].as_u64().unwrap()
            );
            assert!(meter(&raw[..raw.len() - 1]).is_err(), "{}", c["name"]);
            assert!(
                meter(&[raw.as_slice(), &[0x80]].concat()).is_err(),
                "{}",
                c["name"]
            );
        }
        for c in vectors["price"].as_array().unwrap() {
            let number = |key: &str| c[key].as_u64().unwrap();
            let amount = |key: &str| c[key].as_str().unwrap().parse().unwrap();
            assert_eq!(
                price(
                    &amount("execution"),
                    &amount("blob"),
                    serde_json::from_value(c["weights"].clone()).unwrap(),
                    number("rate"),
                    number("min"),
                    number("max")
                ),
                number("price").into()
            );
        }
    }

    #[test]
    fn rejects_decodable_unsupported_envelope() {
        let signature = Signature::new(U256::from(1), U256::from(1), false);
        let tx = TxEnvelope::Eip4844(Signed::new_unhashed(TxEip4844::default().into(), signature));
        assert_eq!(
            meter(&tx.encoded_2718()).unwrap_err().to_string(),
            "unsupported transaction type"
        );
        assert_eq!(
            meter_envelope(&tx).unwrap_err().to_string(),
            "unsupported transaction type"
        );
    }
}
