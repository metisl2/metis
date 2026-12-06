//! Historical Hub output shared by native and execution replay.
use alloy_sol_types::{SolValue, sol, sol_data};
use anyhow::{Result, ensure};
pub const REQUEST_TYPE: u8 = 0x70;
pub const KEY_REVEAL_TYPE: u8 = 0x72;
pub const ITEM_BYTES: usize = 16 * 32;
pub mod kind {
    pub const TOP_UP: u8 = 0;
    pub const FUND_REWARDS: u8 = 1;
    pub const WITHDRAW_PRINCIPAL: u8 = 2;
    pub const CLAIM_BID: u8 = 3;
    pub const CLAIM_REWARD: u8 = 4;
    pub const EXIT: u8 = 5;
    pub const SET_PARAMETERS: u8 = 6;
    pub const APPOINT_VALIDATOR: u8 = 7;
    pub const CREATE_SEQUENCER: u8 = 8;
    pub const APPROVE_SEQUENCER: u8 = 9;
    pub const REVOKE_SEQUENCER: u8 = 10;
    pub const CONFIGURE_PAYOUT: u8 = 11;
    pub const SET_SEQUENCER_KEY: u8 = 12;
    pub const NOMINATE_OWNER: u8 = 13;
    pub const ACCEPT_OWNER: u8 = 14;
    pub const RESTORE_SEQUENCER: u8 = 15;
    pub fn funded(kind: u8) -> bool {
        matches!(kind, TOP_UP | FUND_REWARDS | CREATE_SEQUENCER)
    }
}
sol! {
   struct HubRequest {
       bytes32 schema;
       bytes32 instance;
       uint64 sequence;
       uint8 kind;
       uint64 entity;
       address applicant;
       address recipient;
       uint64 amount;
       uint64 enqueued;
       uint64[5] values;
       address beneficiary;
       bytes32 keyID;
   }
}
pub fn decode_prefix(raw: &[u8], current_from: u64) -> Result<Vec<HubRequest>> {
    const MAX_ITEMS: usize = 16;
    ensure!(
        raw.len() <= 64 + MAX_ITEMS * (64 + ITEM_BYTES),
        "Hub prefix exceeds byte budget"
    );
    let items =
        <sol_data::Array<sol_data::Bytes> as alloy_sol_types::SolType>::abi_decode_validate(raw)?;
    ensure!(
        items.len() <= MAX_ITEMS && items.abi_encode() == raw,
        "noncanonical Hub prefix"
    );
    items
        .into_iter()
        .map(|item| {
            ensure!(item.len() == ITEM_BYTES, "invalid Hub item length");
            let initial = item.starts_with(b"METIS_REQUEST_INITIAL");
            let request = if initial {
                HubRequest::abi_decode_params_validate(&item)?
            } else {
                HubRequest::abi_decode_validate(&item)?
            };
            let label = if initial {
                b"METIS_REQUEST_INITIAL".as_slice()
            } else {
                b"METIS_REQUEST_CURRENT".as_slice()
            };
            let mut schema = [0; 32];
            schema[..label.len()].copy_from_slice(label);
            ensure!(
                request.schema.0 == schema
                    && initial == (request.enqueued < current_from)
                    && request.kind <= kind::RESTORE_SEQUENCER,
                "Hub request schema mismatch"
            );
            let canonical = if initial {
                request.abi_encode_params()
            } else {
                request.abi_encode()
            };
            ensure!(
                canonical.as_slice() == item.as_ref(),
                "noncanonical Hub item"
            );
            Ok(request)
        })
        .collect()
}
