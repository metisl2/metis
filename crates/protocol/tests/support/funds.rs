use super::{Header, bytes, decode_exact, keccak256, rlp_bytes, rlp_list};
use alloy_sol_types::{SolCall, SolValue, sol};
use k256::ecdsa::{RecoveryId, Signature, VerifyingKey};
use num_bigint::BigUint;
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
    fee_owner: [u8; 20],
}

impl Authority {
    pub fn new(manifest: &Value) -> Self {
        let address = |name: &str| bytes(&manifest[name]).try_into().unwrap();
        Self {
            role_call: 0,
            old: address("OperationsVaultOwner"),
            nominee: alloy_primitives::address!("d41c057fd1c78805aac12b0a94a405c0461a6fbb")
                .into_array(),
            fee_owner: address("FeeLedgerOwner"),
        }
    }

    // Authenticate the caller from the type-2 envelope and apply the expected
    // role and receipt status at this index. The caller authenticates the receipt root.
    pub fn apply(&mut self, profile: &Value, raw: &[u8], receipt: &[u8], vault: &mut BigUint) {
        let addresses = &profile["SystemAddresses"];
        let tx = rlp_list(&raw[1..]);
        let to = rlp_bytes(tx[5]);
        let vault_address = bytes(&addresses["L2OperationsVault"]);
        let ledger = bytes(&addresses["L2FeeLedger"]);
        if to != vault_address && to != ledger {
            return;
        }
        assert_eq!(raw[0], 2);
        assert_eq!(receipt[0], 2);
        let unsigned = &tx[..9];
        let mut signed = vec![raw[0]];
        Header {
            list: true,
            payload_length: unsigned.iter().map(|field| field.len()).sum(),
        }
        .encode(&mut signed);
        for field in unsigned {
            signed.extend_from_slice(field);
        }
        let digest = keccak256(&signed);
        let scalar =
            |i| alloy_primitives::U256::from_be_slice(rlp_bytes(tx[i])).to_be_bytes::<32>();
        let sig = Signature::from_scalars(scalar(10), scalar(11)).unwrap();
        let key = VerifyingKey::recover_from_prehash(
            &digest.0,
            &sig,
            RecoveryId::try_from(decode_exact::<u8>(tx[9]).unwrap()).unwrap(),
        )
        .unwrap();
        let signer = keccak256(&key.to_sec1_point(false).as_bytes()[1..]);
        let sender = &signer.0[12..];
        let call = rlp_bytes(tx[7]);
        let receipt = rlp_list(&receipt[1..]);
        let status = decode_exact::<u8>(receipt[0]).unwrap();
        if to == vault_address && call.is_empty() {
            assert_eq!(status, 1);
            *vault += BigUint::from_bytes_be(rlp_bytes(tx[6]));
            return;
        }
        let old = self.old.into();
        let nominee = self.nominee.into();
        let fee_owner = self.fee_owner.into();
        let recipient = alloy_primitives::U160::from(0xabcd)
            .to_be_bytes::<20>()
            .into();
        let amount = if self.role_call == 5 {
            alloy_primitives::U256::from_be_slice(&vault.to_bytes_be())
        } else {
            alloy_primitives::U256::from(100)
        };
        let withdraw = withdrawCall { recipient, amount };
        let nominate = transferOwnershipCall { successor: old };
        let (contract, caller, calldata, expected_status) = match self.role_call {
            0 => (
                &vault_address,
                old,
                transferOwnershipCall { successor: nominee }.abi_encode(),
                1,
            ),
            1 => (&vault_address, nominee, withdraw.abi_encode(), 0),
            2 => (&vault_address, old, withdraw.abi_encode(), 1),
            3 => (
                &vault_address,
                nominee,
                acceptOwnershipCall {}.abi_encode(),
                1,
            ),
            4 => (&vault_address, old, withdraw.abi_encode(), 0),
            5 => (&vault_address, nominee, withdraw.abi_encode(), 1),
            6 => (&ledger, nominee, nominate.abi_encode(), 0),
            7 => (&ledger, fee_owner, nominate.abi_encode(), 1),
            8 => (&vault_address, fee_owner, withdraw.abi_encode(), 0),
            9 => (&ledger, nominee, acceptOwnershipCall {}.abi_encode(), 0),
            10 => (&ledger, old, acceptOwnershipCall {}.abi_encode(), 1),
            11 => (&ledger, fee_owner, nominate.abi_encode(), 0),
            _ => panic!("unexpected additional funds scenario call"),
        };
        assert_eq!(to, contract);
        assert_eq!(sender, caller.as_slice());
        assert_eq!(call, calldata);
        assert_eq!(status, expected_status);
        self.role_call += 1;
        let logs = rlp_list(receipt[3]);
        let mut vault_events = logs
            .into_iter()
            .map(rlp_list)
            .filter(|log| rlp_bytes(log[0]) == vault_address);
        if matches!(self.role_call, 1 | 4) {
            let event = vault_events.next().expect("ownership event");
            let signature = if self.role_call == 1 {
                "OwnershipTransferStarted(address,address)"
            } else {
                "OwnershipTransferred(address,address)"
            };
            let topics = rlp_list(event[1]);
            assert_eq!(rlp_bytes(topics[0]), keccak256(signature.as_bytes()).0);
            assert_eq!(rlp_bytes(topics[1]), old.abi_encode());
            assert_eq!(rlp_bytes(topics[2]), nominee.abi_encode());
            assert!(vault_events.next().is_none());
            return;
        }
        if to != vault_address || status == 0 {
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
        *vault -= BigUint::from_bytes_be(&amount.to_be_bytes::<32>());
    }
    pub fn check_final(&self) {
        assert_eq!(self.role_call, 12, "missing signed funds scenario calls");
    }
}
