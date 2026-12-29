//! Batch-level private openings keyed by authenticated parent CL root.
use alloy_primitives::B256;
use metis_da_blob::manifest::PublishedOpening;
use std::{collections::BTreeMap, sync::LazyLock};

pub fn opening(parent: B256) -> &'static PublishedOpening {
    static OPENINGS: LazyLock<BTreeMap<B256, PublishedOpening>> = LazyLock::new(|| {
        serde_json::from_str(include_str!(
            "../../spec/testvectors/da/published-openings.json"
        ))
        .unwrap()
    });
    OPENINGS
        .get(&parent)
        .unwrap_or_else(|| panic!("no Published opening for {parent}"))
}
