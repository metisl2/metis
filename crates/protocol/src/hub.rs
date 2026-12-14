//! Historical Hub output shared by native and execution replay.
use alloy_sol_types::{SolValue, sol, sol_data};
use anyhow::{Result, ensure};
use std::sync::LazyLock;

fn system_address(name: &str) -> [u8; 20] {
    let profile: serde_json::Value =
        serde_json::from_str(include_str!("../../../genesis/profile.json"))
            .expect("embedded native profile");
    let hub: alloy_primitives::Address =
        serde_json::from_value(profile["SystemAddresses"][name].clone())
            .expect("fixed RequestHub address");
    hub.into_array()
}
static REQUEST_HUB_ADDRESS: LazyLock<[u8; 20]> = LazyLock::new(|| system_address("L2RequestHub"));
pub(crate) static TREASURY_ADDRESS: LazyLock<[u8; 20]> =
    LazyLock::new(|| system_address("L2Treasury"));

pub(crate) fn request_hub_address() -> [u8; 20] {
    *REQUEST_HUB_ADDRESS
}

pub(crate) fn request_id(network: [u8; 32], hub: [u8; 20], sequence: u64) -> [u8; 32] {
    let mut hash = alloy_primitives::Keccak256::new();
    hash.update(crate::payload::domain(b"METIS_HUB_REQUEST"));
    hash.update(network);
    hash.update(hub);
    hash.update(sequence.to_le_bytes());
    hash.finalize().0
}

pub(crate) fn request_pop_digest(
    network: [u8; 32],
    hub: [u8; 20],
    sequence: u64,
    key_id: [u8; 32],
) -> [u8; 32] {
    let mut hash = alloy_primitives::Keccak256::new();
    hash.update(crate::payload::domain(b"METIS_OPERATOR_POP"));
    hash.update(network);
    hash.update(hub);
    hash.update(sequence.to_le_bytes());
    hash.update(key_id);
    hash.finalize().0
}
pub const REQUEST_TYPE: u8 = 0x70;
pub const KEY_REVEAL_TYPE: u8 = 0x72;
pub const ITEM_BYTES: usize = 16 * 32;
const INITIAL_SCHEMA: &[u8] = b"METIS_REQUEST_INITIAL";
const CURRENT_SCHEMA: &[u8] = b"METIS_REQUEST_KEY_REVEAL";
pub mod kind {
    pub const TOP_UP: u8 = 0;
    pub const FUND_REWARDS: u8 = 1;
    pub const WITHDRAW_PRINCIPAL: u8 = 2;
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
    pub const TOP_UP_BID: u8 = 16;
    pub const WITHDRAW_BID_BALANCE: u8 = 17;
    pub const FORCE_REMOVE_SEQUENCER: u8 = 18;

    pub fn funded(kind: u8) -> bool {
        matches!(kind, TOP_UP | TOP_UP_BID | FUND_REWARDS | CREATE_SEQUENCER)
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
pub(crate) const MAX_REQUEST_PREFIX: usize = 16;

pub fn decode_prefix(raw: &[u8], current_from: u64) -> Result<Vec<HubRequest>> {
    ensure!(
        raw.len() <= 64 + MAX_REQUEST_PREFIX * (64 + ITEM_BYTES),
        "Hub prefix exceeds byte budget"
    );
    let items =
        <sol_data::Array<sol_data::Bytes> as alloy_sol_types::SolType>::abi_decode_validate(raw)?;
    ensure!(
        items.len() <= MAX_REQUEST_PREFIX && items.abi_encode() == raw,
        "noncanonical Hub prefix"
    );
    items
        .iter()
        .map(|item| HubRequest::decode_item(item, Some(current_from)))
        .collect()
}

impl HubRequest {
    /// Stored PendingKey requests retain their enqueue schema, including across upgrades.
    pub(crate) fn decode_item(item: &[u8], current_from: Option<u64>) -> Result<Self> {
        ensure!(item.len() == ITEM_BYTES, "invalid Hub item length");
        let request = Self::abi_decode_validate(item)?;
        let initial = item.starts_with(INITIAL_SCHEMA);
        let label = if initial {
            INITIAL_SCHEMA
        } else {
            CURRENT_SCHEMA
        };
        let mut schema = [0; 32];
        schema[..label.len()].copy_from_slice(label);
        ensure!(
            request.schema.0 == schema
                && current_from.is_none_or(|activation| initial == (request.enqueued < activation)),
            "Hub request schema mismatch"
        );
        ensure!(request.abi_encode() == item, "noncanonical Hub item");
        request.validate_fields()?;
        Ok(request)
    }

    pub(crate) fn validate_fields(&self) -> Result<()> {
        use kind::*;
        let reserved = self.values == [0; 5] && self.beneficiary.is_zero() && self.keyID.is_zero();
        match self.kind {
            TOP_UP | TOP_UP_BID => ensure!(
                reserved
                    && self.applicant == self.recipient
                    && !self.applicant.is_zero()
                    && self.amount > 0,
                "invalid owner deposit"
            ),
            FUND_REWARDS => ensure!(
                reserved
                    && self.entity == 0
                    && self.amount > 0
                    && self.recipient.is_zero()
                    && self.applicant.into_array() == *TREASURY_ADDRESS,
                "invalid reward funding"
            ),
            WITHDRAW_PRINCIPAL | WITHDRAW_BID_BALANCE => ensure!(
                reserved
                    && !self.applicant.is_zero()
                    && !self.recipient.is_zero()
                    && self.amount > 0,
                "invalid withdrawal terms"
            ),
            EXIT | FORCE_REMOVE_SEQUENCER => ensure!(
                reserved
                    && !self.applicant.is_zero()
                    && self.recipient.is_zero()
                    && self.amount == 0,
                "invalid exit terms"
            ),
            SET_PARAMETERS..=RESTORE_SEQUENCER => {}
            _ => anyhow::bail!("invalid Hub request kind"),
        }
        Ok(())
    }
}
