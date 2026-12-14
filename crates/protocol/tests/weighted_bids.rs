//! Check complete locally frozen bid sets. Only the winner is available to
//! the signed-history path, which checks the same budget and pricing inputs.
use alloy_primitives::{B256, Keccak256, U256};
use anyhow::Result;
use metis_protocol::native::weighted_score;
use serde::Deserialize;
use std::cmp::Reverse;

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
struct Bid {
    index: u64,
    active: u64,
    bid_balance: u64,
    amount: u64,
    valid: bool,
    score: String,
    tie_hash: B256,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
struct Sample {
    name: String,
    #[serde(rename = "ParentBlockID")]
    parent: B256,
    height: u64,
    min_bond: u64,
    max_bid: u64,
    max_bond_gwei: u64,
    #[serde(rename = "MaxBondBoostBPS")]
    boost: u64,
    bids: Vec<Bid>,
    found: bool,
    winner: u64,
    paid: u64,
    comparisons: usize,
    score_count: usize,
    amount_count: usize,
}

#[test]
fn weighted_bid_vectors() -> Result<()> {
    type Ranking = (U256, u64, Reverse<B256>, Reverse<u64>);
    let cases: Vec<Sample> =
        serde_json::from_str(include_str!("../../../spec/testvectors/weighted-bids.json"))?;
    assert!(
        cases
            .iter()
            .any(|s| s.comparisons == 63 && s.amount_count == 64)
    );
    for row in cases {
        let mut winner: Option<Ranking> = None;
        let mut comparisons = 0;
        let mut scores = 0;
        let mut amounts = 0;
        for bid in row.bids {
            let mut hash = Keccak256::new();
            hash.update(b"METIS_BID_TIE_V1");
            hash.update(row.parent);
            hash.update(row.height.to_le_bytes());
            hash.update(bid.index.to_le_bytes());
            let tie = hash.finalize();
            assert_eq!(tie, bid.tie_hash, "{}", row.name);
            let valid =
                bid.active >= row.min_bond && bid.amount <= row.max_bid.min(bid.bid_balance);
            assert_eq!(valid, bid.valid, "{}", row.name);
            if !valid {
                assert!(bid.score.is_empty());
                continue;
            }
            let score = weighted_score(
                bid.amount,
                bid.active,
                row.min_bond,
                row.max_bond_gwei,
                row.boost,
            )?;
            assert_eq!(score.to_string(), bid.score, "{}", row.name);
            let ranking = (score, bid.amount, Reverse(tie), Reverse(bid.index));
            comparisons += usize::from(winner.is_some());
            if winner.is_none_or(|top| score > top.0) {
                scores = 1;
                amounts = 1;
            } else if let Some(top) = winner
                && top.0 == score
            {
                scores += 1;
                if bid.amount > top.1 {
                    amounts = 1;
                } else if bid.amount == top.1 {
                    amounts += 1;
                }
            }
            winner = winner.max(Some(ranking));
        }
        assert_eq!(
            winner.map(|(_, b, _, Reverse(i))| (i, b)),
            row.found.then_some((row.winner, row.paid)),
            "{}",
            row.name
        );
        assert_eq!(
            (comparisons, scores, amounts),
            (row.comparisons, row.score_count, row.amount_count),
            "{}",
            row.name
        );
    }
    Ok(())
}
