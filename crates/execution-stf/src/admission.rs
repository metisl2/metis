//! Amsterdam admission. Only this closed set of transaction failures can
//! justify INVALID_TRANSACTION. Witness and execution errors propagate.
use super::{BlockEnvironment, State, TransactionMeter};
use alloy_consensus::{Transaction, TxEnvelope, transaction::SignerRecoverable};
use alloy_eips::eip2718::{
    Decodable2718, EIP1559_TX_TYPE_ID, EIP2930_TX_TYPE_ID, EIP7702_TX_TYPE_ID, LEGACY_TX_TYPE_ID,
};
use alloy_primitives::{Address, U256, keccak256};
use alloy_rlp::{Header, PayloadView, decode_exact, encode};
use alloy_trie::KECCAK_EMPTY;
use anyhow::{Context, Result, ensure};
use evm2::{evm::Database, registry::HandlerError};

#[derive(Debug, PartialEq, Eq)]
pub(super) struct Fault(pub &'static str);
impl std::fmt::Display for Fault {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(self.0)
    }
}
impl std::error::Error for Fault {}

pub(super) fn classify(error: HandlerError) -> anyhow::Error {
    match error {
        HandlerError::IntrinsicGasTooLow { .. } => Fault("intrinsic gas").into(),
        // Amsterdam applies the execution cap to max(intrinsic, floor)
        // after both costs fit the declared gas. Geth reports ErrFloorDataGas.
        HandlerError::GasLimitBelowFloor { .. }
        | HandlerError::IntrinsicGasGreaterThanCap { .. } => Fault("floor gas").into(),
        other => other.into(),
    }
}

const ENCODING: Fault = Fault("transaction encoding");
const SIGNATURE: Fault = Fault("transaction signature");
struct Decoded {
    envelope: TxEnvelope,
    sender: Address,
    cap: U256,
    tip: U256,
}
fn list(tag: u8, fields: &[&[u8]]) -> Vec<u8> {
    let mut raw = Vec::new();
    if tag != LEGACY_TX_TYPE_ID {
        raw.push(tag)
    }
    Header {
        list: true,
        payload_length: fields.iter().map(|f| f.len()).sum(),
    }
    .encode(&mut raw);
    for field in fields {
        raw.extend_from_slice(field)
    }
    raw
}

fn check_chain(envelope: &TxEnvelope, expected: u64) -> Result<()> {
    ensure!(
        envelope.chain_id().is_none_or(|chain| chain == expected),
        Fault("chain ID")
    );
    Ok(())
}

// Inspect canonical unsigned RLP integers that the typed host envelope
// cannot represent. EIP-7702 decodes these fields directly as uint256.
fn check_integer_encoding(mut encoded: &[u8], tag: u8) -> Result<()> {
    let data = Header::decode_bytes(&mut encoded, false).map_err(|_| ENCODING)?;
    ensure!(
        encoded.is_empty()
            && data.first() != Some(&0)
            && (tag != EIP7702_TX_TYPE_ID || data.len() <= U256::BYTES),
        ENCODING
    );
    Ok(())
}

// Alloy uses u128 for fee fields. Recover from the unmodified signing
// preimage and check the cap in U256. The EVM sees only the effective
// price, after a full-width up-front balance check.
fn decode(raw: &[u8], base: u64, chain_id: u64) -> Result<Decoded> {
    // RLP positions of the gas price or fee cap and optional priority fee.
    let (tag, mut body, fee, tip_index, count) = match raw.split_first() {
        Some((0xc0..=0xff, _)) => (LEGACY_TX_TYPE_ID, raw, 1, None, 9),
        Some((&EIP2930_TX_TYPE_ID, body)) => (EIP2930_TX_TYPE_ID, body, 2, None, 11),
        Some((&EIP1559_TX_TYPE_ID, body)) => (EIP1559_TX_TYPE_ID, body, 3, Some(2), 12),
        Some((&EIP7702_TX_TYPE_ID, body)) => (EIP7702_TX_TYPE_ID, body, 3, Some(2), 13),
        Some((0..=0x7f, _)) => return Err(Fault("unsupported type").into()),
        _ => return Err(ENCODING.into()),
    };
    if let Ok(envelope) = TxEnvelope::decode_2718_exact(raw) {
        check_chain(&envelope, chain_id)?;
        let sender = SignerRecoverable::recover_signer(&envelope).map_err(|_| SIGNATURE)?;
        let cap = U256::from(envelope.max_fee_per_gas());
        let tip = U256::from(
            envelope
                .max_priority_fee_per_gas()
                .unwrap_or(envelope.max_fee_per_gas()),
        );
        return Ok(Decoded {
            envelope,
            sender,
            cap,
            tip,
        });
    }
    let PayloadView::List(mut fields) = Header::decode_raw(&mut body).map_err(|_| ENCODING)? else {
        return Err(ENCODING.into());
    };
    ensure!(body.is_empty() && fields.len() == count, ENCODING);
    // The value is two fields after gasLimit and one after the recipient.
    // A value wider than U256 decodes as a big integer on types 0, 1 and 2.
    // Recover the original sender before reporting a message conversion error.
    let value_index = fee + 3;
    let value = fields[value_index];
    check_integer_encoding(value, tag)?;
    let wide_value = decode_exact::<U256>(value).is_err();
    let cap = fields[fee];
    check_integer_encoding(cap, tag)?;
    let tip = if let Some(index) = tip_index {
        check_integer_encoding(fields[index], tag)?;
        fields[index]
    } else {
        cap
    };
    // Geth rejects a chain or signature scalar wider than 256 bits at
    // decode. For a decodable envelope, chain selection precedes recovery.
    let parity = count - 3;
    let v: U256 = decode_exact(fields[parity]).map_err(|_| ENCODING)?;
    for field in &fields[parity + 1..] {
        decode_exact::<U256>(field).map_err(|_| ENCODING)?;
    }
    let mut unsigned = fields[..parity].to_vec();
    let chain_bytes;
    let wrong_chain;
    let invalid_parity;
    if tag == LEGACY_TX_TYPE_ID {
        let unprotected = matches!(u8::try_from(v), Ok(0 | 1 | 27 | 28));
        invalid_parity = unprotected && v < U256::from(27);
        wrong_chain = if unprotected {
            false
        } else {
            let chain = if v < U256::from(35) {
                U256::from(v.to::<u64>().wrapping_sub(35) / 2)
            } else {
                (v - U256::from(35)) / U256::from(2)
            };
            chain_bytes = encode(chain);
            unsigned.extend([chain_bytes.as_slice(), &[0x80], &[0x80]]);
            chain != U256::from(chain_id)
        };
    } else {
        let chain: U256 = decode_exact(fields[0]).map_err(|_| ENCODING)?;
        wrong_chain = chain != U256::from(chain_id);
        invalid_parity = v > U256::from(1);
        if wrong_chain {
            fields[0] = &[0x80];
        }
    }
    let digest = keccak256(list(tag, &unsigned));
    if wrong_chain || invalid_parity {
        fields[parity] = if tag == LEGACY_TX_TYPE_ID {
            &[27]
        } else {
            &[0x80]
        };
    }
    if wide_value {
        fields[value_index] = &[0x80];
    }
    fields[fee] = &[0x80];
    if let Some(index) = tip_index {
        fields[index] = &[0x80];
    }
    // Validate the remaining fields, including the signature, before the
    // protocol fee width check. The temporary envelope never enters the EVM.
    let shape = TxEnvelope::decode_2718_exact(&list(tag, &fields)).map_err(|_| ENCODING)?;
    ensure!(!wrong_chain, Fault("chain ID"));
    ensure!(!invalid_parity, SIGNATURE);
    let sig = shape.signature();
    ensure!(sig.normalize_s().is_none(), SIGNATURE);
    let sender = sig
        .recover_address_from_prehash(&digest)
        .map_err(|_| SIGNATURE)?;
    let cap: U256 = decode_exact(cap).map_err(|_| Fault("fee width"))?;
    let tip: U256 = decode_exact(tip).map_err(|_| Fault("tip width"))?;
    ensure!(!wide_value, Fault("value width"));
    let base = U256::from(base);
    let price = if tip_index.is_some() && cap >= base {
        base + tip.min(cap - base)
    } else {
        cap
    };
    // A price above u128 cannot be funded on the current network. Keep
    // the shape for the earlier checks and fail closed if execution is needed.
    let price_bytes = encode(price);
    let tip_bytes = encode(price.checked_sub(base).unwrap_or_default());
    let envelope = if u128::try_from(price).is_ok() {
        fields[fee] = &price_bytes;
        if let Some(index) = tip_index {
            fields[index] = &tip_bytes;
        }
        TxEnvelope::decode_2718_exact(&list(tag, &fields)).context("effective price encoding")?
    } else {
        shape
    };
    Ok(Decoded {
        envelope,
        sender,
        cap,
        tip,
    })
}

pub(super) fn admit(
    p: &BlockEnvironment,
    units: u32,
    meter: &TransactionMeter,
    raw: &[u8],
    db: &mut State,
) -> Result<(TxEnvelope, Address, U256)> {
    let Decoded {
        envelope,
        sender,
        cap,
        tip,
    } = decode(raw, p.base_fee, p.chain_id)?;
    let da = U256::from(metis_da_fees::meter_envelope(&envelope, units)?) * U256::from(p.da_price);
    ensure!(
        db.account(sender)?.unwrap_or_default().balance >= da,
        Fault("DA balance")
    );
    db.adjust_balance(sender, da, false)?;
    db.adjust_balance(p.operations_vault, da, true)?;
    let account = db.account(sender)?.unwrap_or_default();
    ensure!(
        account.nonce == envelope.nonce() && account.nonce != u64::MAX,
        Fault("nonce")
    );
    let gas = envelope.gas_limit();
    ensure!(
        u32::try_from(gas).is_ok(),
        Fault("transaction total gas limit exceeded")
    );
    if account.code_hash != KECCAK_EMPTY {
        ensure!(
            db.get_code_by_hash(&account.code_hash)?.is_eip7702(),
            Fault("sender code")
        );
    }
    ensure!(tip <= cap, Fault("tip above cap"));
    let base = U256::from(p.base_fee);
    ensure!(cap >= base, Fault("fee below base"));
    ensure!(
        envelope
            .authorization_list()
            .is_none_or(|items| !items.is_empty()),
        Fault("empty authorization list")
    );
    ensure!(
        !envelope.is_create()
            || envelope.input().len()
                <= evm2::Version::base(evm2::SpecId::AMSTERDAM).max_initcode_size,
        Fault("initcode length")
    );
    meter.check_reservation(p.gas_limit, gas)?;
    ensure!(
        cap.checked_mul(U256::from(gas))
            .and_then(|fee| fee.checked_add(envelope.value()))
            .is_some_and(|required| required <= account.balance),
        Fault("gas purchase")
    );
    let price = base + tip.min(cap - base);
    // Zero gas cannot admit any transaction, even when an arbitrarily
    // high fee cap passes the zero-cost purchase. For nonzero limits the
    // fork handler computes the EIP-2780 sender/recipient-dependent cost.
    if gas == 0 {
        return Err(Fault("intrinsic gas").into());
    }
    ensure!(
        U256::from(envelope.effective_gas_price(Some(p.base_fee))) == price,
        "unrepresentable effective gas price"
    );
    db.adjust_balance(sender, price * U256::from(gas), false)?;
    Ok((envelope, sender, account.balance))
}

#[test]
fn envelope_error_precedence() -> Result<()> {
    // An unsupported tag takes precedence over a malformed body. A
    // legacy envelope starts with a list, never a literal type zero.
    for (raw, expected) in [
        (&[0x00][..], Fault("unsupported type")),
        (&[0x03, 0xc0], Fault("unsupported type")),
        (&[0x7f], Fault("unsupported type")),
        (&[0x80], ENCODING),
        (&[0xc0], ENCODING),
        (&[0x01, 0xc0], ENCODING),
        (&[0x02, 0xc0], ENCODING),
        (&[0x04, 0xc0], ENCODING),
    ] {
        let error = decode(raw, 1, 761001).err().unwrap().downcast::<Fault>()?;
        assert_eq!(error, expected, "{raw:?}");
    }
    Ok(())
}

#[test]
fn fee_width_and_signature() -> Result<()> {
    let rows: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/invalid-transaction.json"
    ))?;
    let cases = rows["rows"].as_array().unwrap();
    assert_eq!(cases.len(), 4);
    for row in cases {
        let raw: alloy_primitives::Bytes = serde_json::from_value(row["raw"].clone())?;
        let expected: Address = serde_json::from_value(rows["sender"].clone())?;
        let mut body = &raw[1..];
        let PayloadView::List(fields) = Header::decode_raw(&mut body)? else {
            unreachable!()
        };
        let digest: alloy_primitives::B256 = serde_json::from_value(row["hash"].clone())?;
        assert_eq!(keccak256(list(EIP1559_TX_TYPE_ID, &fields[..9])), digest);
        if row["first"] == "fee-width" {
            assert_eq!(
                decode(&raw, 1, 761001).err().unwrap().downcast::<Fault>()?,
                Fault("fee width")
            );
        } else {
            assert_eq!(row["first"], "nonce", "{}", row["name"]);
            let tx = decode(&raw, 1, 761001)?;
            assert_eq!(tx.sender, expected);
            assert_eq!(tx.cap.to_string(), row["cap"]);
            assert_eq!(tx.envelope.effective_gas_price(Some(1)), 2);
        }
    }
    Ok(())
}
