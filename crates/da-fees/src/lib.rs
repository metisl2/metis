//! DA meter for transactions authenticated by an execution header.
use alloy_consensus::{Transaction, TxEnvelope};
use alloy_eips::eip2718::{
    Decodable2718, EIP1559_TX_TYPE_ID, EIP2930_TX_TYPE_ID, EIP7702_TX_TYPE_ID,
};
use alloy_primitives::{Address, B256, U256, U512};
use alloy_rlp::{Decodable, Header};
use anyhow::{Result, ensure};

pub fn meter(raw: &[u8], envelope_units: u32) -> Result<u64> {
    let envelope = match TxEnvelope::decode_2718_exact(raw) {
        Ok(tx) => tx,
        Err(_) => wide_fee_shape(raw)?,
    };
    meter_envelope(&envelope, envelope_units)
}

// The meter takes authenticated bytes. Alloy stores fees in u128, while
// V1 allows u256. Validate the scalars and substitute zero only for the
// unmetered prices. Never use this temporary shape for sender recovery.
fn wide_fee_shape(raw: &[u8]) -> Result<TxEnvelope> {
    let (tag_len, prices) = match raw.first().copied() {
        Some(0xc0..=0xff) => (0, 1),
        Some(EIP2930_TX_TYPE_ID) => (1, 1),
        Some(EIP1559_TX_TYPE_ID | EIP7702_TX_TYPE_ID) => (1, 2),
        _ => anyhow::bail!("unsupported transaction type"),
    };
    let mut body = &raw[tag_len..];
    let fields = Header::decode_bytes(&mut body, true)?;
    ensure!(body.is_empty(), "trailing transaction bytes");
    let mut rest = fields;
    if tag_len != 0 {
        u64::decode(&mut rest)?; // chain ID
    }
    u64::decode(&mut rest)?; // nonce
    let prefix = &fields[..fields.len() - rest.len()];
    let mut wide = false;
    for _ in 0..prices {
        wide |= U256::decode(&mut rest)? > U256::from(u128::MAX);
    }
    ensure!(wide, "invalid transaction encoding");
    let mut shape = Vec::with_capacity(raw.len());
    shape.extend_from_slice(&raw[..tag_len]);
    Header {
        list: true,
        payload_length: prefix.len() + prices + rest.len(),
    }
    .encode(&mut shape);
    shape.extend_from_slice(prefix);
    shape.resize(shape.len() + prices, 0x80);
    shape.extend_from_slice(rest);
    Ok(TxEnvelope::decode_2718_exact(&shape)?)
}

pub fn meter_envelope(tx: &TxEnvelope, envelope_units: u32) -> Result<u64> {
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
    let mut units = u64::from(envelope_units) + tx.input().len() as u64;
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
    execution: U256,
    blob: U256,
    weights: [u64; 2],
    rate: u64,
    minimum: u64,
    maximum: u64,
) -> u64 {
    const SCALE: u64 = 1_000_000;
    // Two 256 × 64 products, their sum and another 64-bit factor fit in 385 bits.
    let cost = (U512::from(execution) * U512::from(weights[1])
        + U512::from(blob) * U512::from(weights[0]))
        * U512::from(rate);
    cost.div_ceil(U512::from(SCALE * SCALE))
        .clamp(U512::from(minimum), U512::from(maximum))
        .to()
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_consensus::{Signed, TxEip4844};
    use alloy_eips::eip2718::Encodable2718;
    use alloy_primitives::{Signature, hex};
    use serde_json::Value;

    const V1_ENVELOPE_UNITS: u32 = 128;

    #[test]
    fn fee_vectors() {
        let vectors: Value =
            serde_json::from_str(include_str!("../../../spec/testvectors/da-fees.json")).unwrap();
        for c in vectors["meter"].as_array().unwrap() {
            let raw =
                hex::decode(c["envelope"].as_str().unwrap().strip_prefix("0x").unwrap()).unwrap();
            assert_eq!(
                meter(&raw, V1_ENVELOPE_UNITS).unwrap(),
                c["units"].as_u64().unwrap()
            );
            let envelope = TxEnvelope::decode_2718_exact(&raw).unwrap();
            assert_eq!(
                meter_envelope(&envelope, V1_ENVELOPE_UNITS).unwrap(),
                c["units"].as_u64().unwrap()
            );
            assert!(
                meter(&raw[..raw.len() - 1], V1_ENVELOPE_UNITS).is_err(),
                "{}",
                c["name"]
            );
            assert!(
                meter(&[raw.as_slice(), &[0x80]].concat(), V1_ENVELOPE_UNITS).is_err(),
                "{}",
                c["name"]
            );
        }
        for c in vectors["price"].as_array().unwrap() {
            let number = |key: &str| c[key].as_u64().unwrap();
            let amount = |key: &str| c[key].as_str().unwrap().parse().unwrap();
            assert_eq!(
                price(
                    amount("execution"),
                    amount("blob"),
                    serde_json::from_value(c["weights"].clone()).unwrap(),
                    number("rate"),
                    number("min"),
                    number("max")
                ),
                number("price")
            );
        }
    }

    #[test]
    fn meter_full_width_envelopes() {
        let vectors: Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/invalid-transaction.json"
        ))
        .unwrap();
        let units = |row: &Value| {
            meter(
                &hex::decode(row["raw"].as_str().unwrap()).unwrap(),
                V1_ENVELOPE_UNITS,
            )
        };
        for row in vectors["rows"].as_array().unwrap() {
            if row["first"] == "fee width" {
                assert!(units(row).is_err());
            } else {
                assert_eq!(units(row).unwrap(), 128);
            }
        }
        for name in [
            "wide unprotected legacy",
            "wide protected legacy",
            "wide EIP-2930",
            "wide EIP-1559",
            "wide EIP-7702",
        ] {
            let row = vectors["ordering"]
                .as_array()
                .unwrap()
                .iter()
                .find(|r| r["name"] == name)
                .expect(name);
            assert_eq!(
                units(row).unwrap(),
                row["debit"].as_u64().unwrap(),
                "{name}"
            );
            let mut bytes = hex::decode(row["raw"].as_str().unwrap()).unwrap();
            assert!(meter(&bytes[..bytes.len() - 1], V1_ENVELOPE_UNITS).is_err());
            bytes.push(0x80);
            assert!(meter(&bytes, V1_ENVELOPE_UNITS).is_err());
        }
    }

    #[test]
    fn wide_price_rounds_once_before_clamping() {
        for (execution, blob, weights, rate, expected) in [
            (U256::MAX, U256::MAX, [u64::MAX; 2], u64::MAX, u64::MAX),
            (U256::MAX, U256::ONE, [1, 0], 1, 1),
            (U256::from(999_999_999_999u64), U256::ONE, [1, 1], 1, 1),
            (U256::from(1_000_000_000_000u64), U256::ONE, [1, 1], 1, 2),
        ] {
            assert_eq!(price(execution, blob, weights, rate, 0, u64::MAX), expected);
        }
    }

    #[test]
    fn rejects_decodable_unsupported_envelope() {
        let signature = Signature::new(U256::from(1), U256::from(1), false);
        let tx = TxEnvelope::Eip4844(Signed::new_unhashed(TxEip4844::default().into(), signature));
        assert_eq!(
            meter(&tx.encoded_2718(), V1_ENVELOPE_UNITS)
                .unwrap_err()
                .to_string(),
            "unsupported transaction type"
        );
        assert_eq!(
            meter_envelope(&tx, V1_ENVELOPE_UNITS)
                .unwrap_err()
                .to_string(),
            "unsupported transaction type"
        );
    }
}
