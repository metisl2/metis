//! Historical Hub output shared by native and execution replay.
use alloy_sol_types::{SolValue, sol, sol_data};
use anyhow::{Result, ensure};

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
       uint64 enqueuedExecutionTime;
       bytes32 instance;
       uint64 sequence;
       uint64 enqueuedHeight;
       uint8 kind;
       uint64 entity;
       address applicant;
       address recipient;
       uint64 amount;
       uint64[5] values;
       address beneficiary;
       bytes32 keyID;
   }
}
pub(crate) const MAX_REQUEST_PREFIX: usize = 16;

pub fn decode_prefix(raw: &[u8]) -> Result<Vec<HubRequest>> {
    decode_prefix_with(raw, crate::ReplaySchedule::client)
}

/// Resolve all enqueues under the authenticated schedule for their network.
/// A Guest passes the same verified prefix for each item in this Batch.
pub fn decode_prefix_with<'a>(
    raw: &[u8],
    resolve: impl Fn(alloy_primitives::B256) -> crate::ReplaySchedule<'a>,
) -> Result<Vec<HubRequest>> {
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
        .map(|item| HubRequest::decode_item(item, &resolve))
        .collect()
}

impl HubRequest {
    pub(crate) fn decode_item<'a>(
        item: &[u8],
        resolve: impl FnOnce(alloy_primitives::B256) -> crate::ReplaySchedule<'a>,
    ) -> Result<Self> {
        ensure!(item.len() == ITEM_BYTES, "invalid Hub item length");
        // Select the historical decoder from the bounded common header before
        // interpreting the request fields. Replay also authenticates the bytes
        // against the Hub output and checks the enqueue bounds.
        let time = u64::abi_decode_validate(&item[..32])?;
        ensure!(time > 0, "missing Hub enqueue time");
        let network = alloy_primitives::B256::from_slice(&item[32..64]);
        let selected = resolve(network);
        ensure!(network == selected.network(), "unexpected Hub network");
        selected.plan().rules_at(time)?;
        let request = Self::abi_decode_validate(item)?;
        ensure!(request.abi_encode() == item, "noncanonical Hub item");
        request.validate_fields()?;
        Ok(request)
    }

    pub fn verify_enqueue(&self, height: u64, time: u64) -> Result<()> {
        ensure!(
            self.enqueuedHeight > 0
                && self.enqueuedHeight <= height
                && self.enqueuedExecutionTime <= time
                && (self.enqueuedHeight == height) == (self.enqueuedExecutionTime == time),
            "invalid Hub enqueue height or time"
        );
        Ok(())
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
                    && self.applicant == crate::addresses::L2_TREASURY,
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

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn historical_enqueue() -> Result<()> {
        let mut raw = [0u8; ITEM_BYTES];
        for (index, value) in [(0, 999u64), (1, 1), (2, 17), (3, 1), (6, 7), (7, 7), (8, 1)] {
            raw[index * 32 + 24..(index + 1) * 32].copy_from_slice(&value.to_be_bytes());
        }
        let schedule = crate::Schedule::new(
            crate::ProtocolVersion::V1,
            990,
            vec![crate::ProtocolUpgrade {
                timestamp: 1000,
                version: crate::ProtocolVersion(2),
            }],
        )?;
        let vector: serde_json::Value = serde_json::from_str(include_str!(
            "../../../spec/testvectors/da/settlement-config.json"
        ))?;
        let public = serde_json::from_value(vector["prefixes"][1]["scheduleCommitment"].clone())?;
        let network = alloy_primitives::B256::from_slice(&raw[32..64]);
        let source = crate::ReplaySchedule::from_witness(
            network,
            crate::ProtocolVersion(2),
            public,
            &schedule,
        )?;
        let item = HubRequest::decode_item(&raw, |_| source)?;
        // The witness activates V2 at 1000. The client's own schedule stays
        // at V1 even when the isolated build has both decoders.
        let mut after = raw;
        after[24..32].copy_from_slice(&1000u64.to_be_bytes());
        assert_eq!(
            HubRequest::decode_item(&after, |_| source).is_ok(),
            cfg!(metis_test_versions)
        );
        assert!(HubRequest::decode_item(&after, crate::ReplaySchedule::client).is_ok());
        item.verify_enqueue(1, 999)?;
        assert_eq!(
            schedule
                .rules_at(item.enqueuedExecutionTime)?
                .protocol_version,
            crate::ProtocolVersion::V1
        );
        let request = request_id(
            item.instance.0,
            crate::addresses::L2_REQUEST_HUB.into_array(),
            item.sequence,
        );
        item.verify_enqueue(4, 1001)?;
        assert_eq!(schedule.version_at(1001), crate::ProtocolVersion(2));
        assert_eq!(
            request,
            alloy_primitives::hex!(
                "fae50bbd8651ce6f941863216c515f2d8ad1d8cbda73ec1010b04c7c7e509d04"
            )
        );
        for (height, time) in [(1, 1000), (2, 999), (3, 998), (0, 999)] {
            assert!(item.verify_enqueue(height, time).is_err());
        }
        assert_eq!(item.abi_encode(), raw);
        raw[0] = 1;
        assert!(HubRequest::decode_item(&raw, |_| source).is_err());
        raw[..32].fill(0);
        assert!(HubRequest::decode_item(&raw, |_| source).is_err());
        Ok(())
    }
}
