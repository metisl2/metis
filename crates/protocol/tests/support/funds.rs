use super::{bytes, decode_exact, keccak256, rlp_bytes, rlp_list};
use alloy_consensus::{Transaction, TxEnvelope, transaction::SignerRecoverable};
use alloy_eips::eip2718::Decodable2718;
use alloy_primitives::U256;
use alloy_sol_types::{SolCall, SolValue, sol};
use metis_protocol::addresses::L2_OPERATIONS_VAULT;
use serde_json::Value;

sol! {
    function transferOwnership(address successor);
    function acceptOwnership();
    function withdraw(address recipient, uint256 amount);
}

// The signed role calls expected from the public funds scenario, in transaction order.
pub struct Authority {
    role_call: usize,
    old: [u8; 20],
    nominee: [u8; 20],
    outsider: [u8; 20],
}

impl Authority {
    pub fn new(manifest: &Value) -> Self {
        let address = |name: &str| bytes(&manifest[name]).try_into().unwrap();
        Self {
            role_call: 0,
            old: address("OperationsVaultOwner"),
            nominee: alloy_primitives::address!("d41c057fd1c78805aac12b0a94a405c0461a6fbb")
                .into_array(),
            outsider: alloy_primitives::address!("f1f6619b38a98d6de0800f1defc0a6399eb6d30c")
                .into_array(),
        }
    }

    // Authenticate the caller from the type-2 envelope and apply the expected
    // role and receipt status at this index. The caller authenticates the receipt root.
    pub fn apply(&mut self, raw: &[u8], receipt: &[u8], vault: &mut U256) {
        let tx = TxEnvelope::decode_2718_exact(raw).unwrap();
        let Some(recipient) = tx.to() else { return };
        let to = recipient.as_slice();
        let vault_address = L2_OPERATIONS_VAULT.as_slice();
        if to != vault_address {
            return;
        }
        assert!(tx.is_eip1559());
        assert_eq!(receipt[0], alloy_eips::eip2718::EIP1559_TX_TYPE_ID);
        let sender = tx.recover_signer().unwrap();
        let call = tx.input().as_ref();
        let receipt = rlp_list(&receipt[1..]);
        let status = decode_exact::<u8>(receipt[0]).unwrap();
        if call.is_empty() {
            assert_eq!(status, 1);
            *vault = vault.checked_add(tx.value()).unwrap();
            return;
        }
        let old = self.old.into();
        let nominee = self.nominee.into();
        let outsider = self.outsider.into();
        let recipient = alloy_primitives::U160::from(0xabcd)
            .to_be_bytes::<20>()
            .into();
        let amount = if self.role_call == 5 {
            *vault
        } else {
            alloy_primitives::U256::from(100)
        };
        let withdraw = withdrawCall { recipient, amount };
        let nominate = transferOwnershipCall { successor: old };
        let (contract, caller, calldata, expected_status) = match self.role_call {
            0 => (
                vault_address,
                old,
                transferOwnershipCall { successor: nominee }.abi_encode(),
                1,
            ),
            1 => (vault_address, nominee, withdraw.abi_encode(), 0),
            2 => (vault_address, old, withdraw.abi_encode(), 1),
            3 => (
                vault_address,
                nominee,
                acceptOwnershipCall {}.abi_encode(),
                1,
            ),
            4 => (vault_address, old, withdraw.abi_encode(), 0),
            5 => (vault_address, nominee, withdraw.abi_encode(), 1),
            6 => (vault_address, outsider, nominate.abi_encode(), 0),
            7 => (vault_address, nominee, nominate.abi_encode(), 1),
            8 => (vault_address, outsider, withdraw.abi_encode(), 0),
            9 => (
                vault_address,
                outsider,
                acceptOwnershipCall {}.abi_encode(),
                0,
            ),
            10 => (
                vault_address,
                nominee,
                transferOwnershipCall {
                    successor: alloy_primitives::Address::ZERO,
                }
                .abi_encode(),
                1,
            ),
            11 => (vault_address, old, acceptOwnershipCall {}.abi_encode(), 0),
            _ => panic!("unexpected additional funds scenario call"),
        };
        assert_eq!(to, contract);
        assert_eq!(sender, caller);
        assert_eq!(call, calldata);
        assert_eq!(status, expected_status);
        self.role_call += 1;
        let logs = rlp_list(receipt[3]);
        let mut vault_events = logs
            .into_iter()
            .map(rlp_list)
            .filter(|log| rlp_bytes(log[0]) == vault_address);
        if matches!(self.role_call, 1 | 4 | 8 | 11) {
            let event = vault_events.next().expect("ownership event");
            let signature = if self.role_call != 4 {
                "OwnershipTransferStarted(address,address)"
            } else {
                "OwnershipTransferred(address,address)"
            };
            let topics = rlp_list(event[1]);
            assert_eq!(rlp_bytes(topics[0]), keccak256(signature.as_bytes()).0);
            let (from, to) = match self.role_call {
                8 => (nominee, old),
                11 => (nominee, alloy_primitives::Address::ZERO),
                _ => (old, nominee),
            };
            assert_eq!(rlp_bytes(topics[1]), from.abi_encode());
            assert_eq!(rlp_bytes(topics[2]), to.abi_encode());
            assert!(vault_events.next().is_none());
            return;
        }
        if status == 0 {
            assert!(vault_events.next().is_none());
            return;
        }
        let event = vault_events.next().expect("Withdrawal");
        assert!(vault_events.next().is_none());
        let topics = rlp_list(event[1]);
        assert_eq!(topics.len(), 3);
        assert_eq!(
            rlp_bytes(topics[0]),
            keccak256(b"Withdrawal(address,address,uint256)").0
        );
        assert_eq!(rlp_bytes(topics[1]), caller.abi_encode());
        assert_eq!(rlp_bytes(topics[2]), &call[4..36]);
        assert_eq!(rlp_bytes(event[2]), &call[36..]);
        *vault = vault.checked_sub(amount).unwrap();
    }
    pub fn check_final(&self) {
        assert_eq!(self.role_call, 12, "missing signed funds scenario calls");
    }
}
