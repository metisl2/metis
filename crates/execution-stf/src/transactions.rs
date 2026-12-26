//! Decoding and hashing of transactions in place. One transaction can fill a
//! whole block, and a Guest pays for every copy and every hash of it.

use alloy_consensus::{
    Signed, TxEip1559, TxEnvelope,
    crypto::secp256k1::recover_signer,
    transaction::{RlpEcdsaEncodableTx, SignerRecoverable},
};
use alloy_eips::eip2718::{Decodable2718, EIP1559_TX_TYPE_ID};
use alloy_primitives::{Address, B256, Bytes, Signature};
use alloy_rlp::{Decodable, EMPTY_STRING_CODE, Encodable, Header, encode_fixed_size};
use alloy_trie::EMPTY_ROOT_HASH;
use anyhow::{Result, ensure};
use metis_protocol::keccak256_parts;

/// The envelope of a raw transaction and its sender: what `decode_2718_exact`
/// and `recover_signer` give. The input of an EIP-1559 transaction is a slice
/// of `raw`, and its signing hash is taken over the fields as `raw` has them.
pub(crate) fn decode(raw: &Bytes) -> Result<(TxEnvelope, Address)> {
    if raw.first() == Some(&EIP1559_TX_TYPE_ID) {
        return decode_eip1559(raw);
    }
    let envelope = TxEnvelope::decode_2718_exact(raw)?;
    let sender = envelope.recover_signer()?;
    Ok((envelope, sender))
}

fn decode_eip1559(raw: &Bytes) -> Result<(TxEnvelope, Address)> {
    let mut buf = &raw[1..];
    let fields = Header::decode_bytes(&mut buf, true)?;
    ensure!(buf.is_empty(), "bytes after the transaction");

    let mut buf = fields;
    let tx = TxEip1559 {
        chain_id: Decodable::decode(&mut buf)?,
        nonce: Decodable::decode(&mut buf)?,
        max_priority_fee_per_gas: Decodable::decode(&mut buf)?,
        max_fee_per_gas: Decodable::decode(&mut buf)?,
        gas_limit: Decodable::decode(&mut buf)?,
        to: Decodable::decode(&mut buf)?,
        value: Decodable::decode(&mut buf)?,
        input: raw.slice_ref(Header::decode_bytes(&mut buf, false)?),
        access_list: Decodable::decode(&mut buf)?,
    };
    let unsigned = &fields[..fields.len() - buf.len()];
    let signature = Signature::decode_rlp_vrs(&mut buf, bool::decode)?;
    ensure!(buf.is_empty(), "fields after the signature");

    // RLP has one encoding of these fields and the decoder takes no other, so
    // `unsigned` is what encoding them again would give.
    ensure!(
        unsigned.len() == tx.rlp_encoded_fields_length(),
        "transaction fields are not canonical"
    );
    let mut head = vec![EIP1559_TX_TYPE_ID];
    tx.rlp_header().encode(&mut head);
    let sender = recover_signer(
        &signature,
        B256::from(keccak256_parts(&[&head, unsigned]).0),
    )?;
    // Not `into`, which hashes the transaction.
    let envelope = TxEnvelope::Eip1559(Signed::new_unhashed(tx, signature));
    Ok((envelope, sender))
}

/// `ordered_trie_root_encoded`, which copies every item twice before it
/// hashes it.
pub(crate) fn root(items: &[Bytes]) -> B256 {
    if items.is_empty() {
        return EMPTY_ROOT_HASH;
    }
    let mut leaves: Vec<(Vec<u8>, &[u8])> = items
        .iter()
        .enumerate()
        .map(|(index, item)| {
            let key = encode_fixed_size(&index);
            (
                key.iter().flat_map(|b| [b >> 4, b & 15]).collect(),
                item.as_ref(),
            )
        })
        .collect();
    leaves.sort_unstable_by(|a, b| a.0.cmp(&b.0));
    node(&leaves, 0, true)
        .try_into_hash()
        .expect("the root is always hashed")
}

/// How a node appears in its parent: its hash, or itself if it is shorter.
enum NodeRef {
    Hash(B256),
    Inline(Vec<u8>),
}

impl NodeRef {
    /// The node that is a list of `head`, then `value` as a string if given.
    fn new(head: &[u8], value: Option<&[u8]>, root: bool) -> Self {
        // A single byte below 0x80 is its own encoding.
        let mut value_head = Vec::with_capacity(9);
        if let Some(value) = value
            && !matches!(value, [byte] if *byte < EMPTY_STRING_CODE)
        {
            Header {
                list: false,
                payload_length: value.len(),
            }
            .encode(&mut value_head);
        }
        let value = value.unwrap_or_default();
        let mut list = Vec::with_capacity(9);
        Header {
            list: true,
            payload_length: head.len() + value_head.len() + value.len(),
        }
        .encode(&mut list);
        let parts = [&list[..], head, &value_head, value];
        if !root && parts.iter().map(|p| p.len()).sum::<usize>() < 32 {
            Self::Inline(parts.concat())
        } else {
            Self::Hash(keccak256_parts(&parts).0.into())
        }
    }

    fn encode(&self, out: &mut Vec<u8>) {
        match self {
            Self::Hash(hash) => hash.encode(out),
            Self::Inline(node) => out.extend_from_slice(node),
        }
    }

    fn try_into_hash(self) -> Option<B256> {
        match self {
            Self::Hash(hash) => Some(hash),
            Self::Inline(_) => None,
        }
    }
}

/// The hex-prefix encoding of a path, as an RLP string.
fn encode_path(path: &[u8], leaf: bool, out: &mut Vec<u8>) {
    let flag = if leaf { 0x20 } else { 0 };
    let (first, rest) = if path.len() % 2 == 1 {
        (flag | 0x10 | path[0], &path[1..])
    } else {
        (flag, path)
    };
    let mut bytes = vec![first];
    bytes.extend(rest.as_chunks().0.iter().map(|[a, b]| a << 4 | b));
    bytes.as_slice().encode(out);
}

/// The node over sorted `leaves` that share their first `depth` nibbles. No
/// key, being an RLP item, is a prefix of another, so no branch has a value.
fn node(leaves: &[(Vec<u8>, &[u8])], depth: usize, root: bool) -> NodeRef {
    let mut head = Vec::new();
    let (first, last) = (&leaves[0], &leaves[leaves.len() - 1]);
    if leaves.len() == 1 {
        encode_path(&first.0[depth..], true, &mut head);
        return NodeRef::new(&head, Some(first.1), root);
    }
    let shared = first.0[depth..]
        .iter()
        .zip(&last.0[depth..])
        .take_while(|(a, b)| a == b)
        .count();
    if shared > 0 {
        encode_path(&first.0[depth..depth + shared], false, &mut head);
        node(leaves, depth + shared, false).encode(&mut head);
        return NodeRef::new(&head, None, root);
    }
    let mut rest = leaves;
    for nibble in 0..16 {
        let (child, after) = rest.split_at(rest.partition_point(|l| l.0[depth] == nibble));
        if child.is_empty() {
            head.push(EMPTY_STRING_CODE);
        } else {
            node(child, depth + 1, false).encode(&mut head);
        }
        rest = after;
    }
    head.push(EMPTY_STRING_CODE);
    NodeRef::new(&head, None, root)
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloy_consensus::{SignableTransaction, TxEip2930, TxLegacy};
    use alloy_eips::{
        eip2718::Encodable2718,
        eip2930::{AccessList, AccessListItem},
    };
    use alloy_primitives::{TxKind, U256, keccak256};
    use alloy_trie::root::ordered_trie_root_encoded;

    struct Random(u64);

    impl Random {
        fn next(&mut self) -> u64 {
            self.0 ^= self.0 << 13;
            self.0 ^= self.0 >> 7;
            self.0 ^= self.0 << 17;
            self.0
        }

        fn bytes(&mut self, len: usize) -> Vec<u8> {
            (0..len).map(|_| self.next() as u8).collect()
        }
    }

    #[test]
    fn root_is_that_of_the_trie() {
        let mut random = Random(0x9e37_79b9_7f4a_7c15);
        for count in (0..20).chain([55, 127, 128, 129, 130, 255, 256, 257, 300]) {
            // Short items make nodes that their parents hold inline.
            for longest in [1, 3, 30, 40, 300] {
                let items: Vec<Bytes> = (0..count)
                    .map(|_| {
                        let len = random.next() as usize % (longest + 1);
                        random.bytes(len).into()
                    })
                    .collect();
                assert_eq!(
                    root(&items),
                    ordered_trie_root_encoded(&items),
                    "{count} items of up to {longest} bytes"
                );
            }
        }
        for len in [54, 55, 56, 57, 255, 256, 257, 65_535, 65_536, 900_000] {
            let items = [Bytes::from(random.bytes(len))];
            assert_eq!(root(&items), ordered_trie_root_encoded(&items), "{len}");
        }
    }

    /// What `decode` replaces.
    fn upstream(raw: &[u8]) -> Result<(TxEnvelope, Address)> {
        let envelope = TxEnvelope::decode_2718_exact(raw)?;
        let sender = envelope.recover_signer()?;
        Ok((envelope, sender))
    }

    fn check(raw: Vec<u8>) -> bool {
        let raw = Bytes::from(raw);
        match (decode(&raw), upstream(&raw)) {
            (Ok(got), Ok(expected)) => {
                assert_eq!(got, expected, "{raw}");
                assert_eq!(got.0.tx_hash(), &keccak256(&raw));
                assert_eq!(got.0.encoded_2718(), raw);
                true
            }
            (Err(_), Err(_)) => false,
            (got, expected) => panic!("{got:?}, not {expected:?}: {raw}"),
        }
    }

    fn signed<T: SignableTransaction<Signature>>(tx: T, random: &mut Random) -> Signed<T> {
        // Some r is not a point, and both sides must then refuse it.
        let r = U256::from_be_slice(&random.bytes(32));
        let s = U256::from_be_slice(&random.bytes(32)) >> 2;
        Signed::new_unhashed(tx, Signature::new(r, s, random.next() % 2 == 1))
    }

    #[test]
    fn transactions_decode_as_upstream() {
        let mut random = Random(0x2545_f491_4f6c_dd1d);
        let (mut accepted, mut refused) = (0, 0);
        for len in (0..60).chain([255, 256, 1_000, 65_536, 200_000]) {
            let tx = TxEip1559 {
                chain_id: random.next() % 300,
                nonce: random.next() >> (random.next() % 64),
                gas_limit: random.next() >> (random.next() % 64),
                max_fee_per_gas: u128::from(random.next()) << (random.next() % 60),
                max_priority_fee_per_gas: u128::from(random.next() % 2),
                to: if len % 3 == 0 {
                    TxKind::Create
                } else {
                    TxKind::Call(Address::from_slice(&random.bytes(20)))
                },
                value: U256::from_be_slice(&random.bytes(len % 33)),
                access_list: AccessList(
                    (0..len % 4)
                        .map(|n| AccessListItem {
                            address: Address::from_slice(&random.bytes(20)),
                            storage_keys: (0..n).map(|_| B256::repeat_byte(n as u8)).collect(),
                        })
                        .collect(),
                ),
                input: random.bytes(len).into(),
            };
            let raw = TxEnvelope::from(signed(tx, &mut random)).encoded_2718();
            if check(raw.clone()) {
                accepted += 1;
            }
            if raw.len() > 2_000 {
                continue;
            }
            // Every byte changed, and every length cut or extended.
            for at in 0..raw.len() {
                for change in [1, 0x80, 0xff, random.next() as u8 | 1] {
                    let mut raw = raw.clone();
                    raw[at] ^= change;
                    refused += usize::from(!check(raw));
                }
                check(raw[..at].to_vec());
            }
            check([&raw[..], &[0x80]].concat());
        }
        assert!(accepted > 10 && refused > 1_000, "{accepted} {refused}");

        for _ in 0..20 {
            let input = Bytes::from(random.bytes(50));
            let legacy = TxLegacy {
                chain_id: Some(7),
                input: input.clone(),
                ..Default::default()
            };
            let access = TxEip2930 {
                chain_id: 7,
                input,
                ..Default::default()
            };
            check(TxEnvelope::from(signed(legacy, &mut random)).encoded_2718());
            check(TxEnvelope::from(signed(access, &mut random)).encoded_2718());
        }
    }

    #[test]
    fn the_input_is_a_slice_of_the_transaction() {
        let mut random = Random(7);
        let raw = loop {
            let tx = TxEip1559 {
                input: random.bytes(100).into(),
                ..Default::default()
            };
            let raw = Bytes::from(TxEnvelope::from(signed(tx, &mut random)).encoded_2718());
            if decode(&raw).is_ok() {
                break raw;
            }
        };
        let (envelope, _) = decode(&raw).unwrap();
        let input = alloy_consensus::Transaction::input(&envelope);
        assert!(raw.as_ptr_range().contains(&input.as_ptr()));
    }
}
