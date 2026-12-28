//! Segment-local field projection. Only the coding predecessor resets at a seam.
use anyhow::{Context, Result, ensure};
use metis_protocol::{
    ReplaySchedule,
    key_reveal::KeyRevealFaultLocator,
    l1::AnchorValue,
    normal::{
        AuctionProduction, Bid, BuildContext, CandidateBytes, DecisionEvidence, Head, Header,
        INVALID_CANDIDATE_SSZ, INVALID_KEY_REVEAL, INVALID_PAYLOAD, INVALID_TRANSACTION,
        MAX_CANDIDATE_BYTES, MAX_RECORD_BYTES, MIN_CANDIDATE_BYTES, NO_REVEAL, NORMAL, Production,
        RESULT_PACING_SECONDS, ReconstructedReplay, ReplayInputs, ResultBody, Selection,
        ValidatorProduction, invalid_extent,
    },
    payload::{CANDIDATE_OBJECT, NATIVE_SSZ, ObjectDescriptor},
};
use ssz::Decode;
use tree_hash::TreeHash;

// The low two bits retain ResultHeader.Kind. Only NORMAL can set the
// Validator production bit.
const KIND_MASK: u8 = 0b11;
const VALIDATOR: u8 = (1 << 2) | NORMAL;
// tag, ValidatorKeyID, OpenTime, ExecutionTime. Segment-specific
// parent fields are inserted immediately after the tag.
const BEFORE_PLAN: usize = 1 + 32 + 2 * 8;
const COMMON: usize = BEFORE_PLAN + 32 + 8 + 32;
const FIRST: usize = 4 * 32 + 3 * 8;
const BID: usize = 6 * 8 + 2 * 32;
const HASH_AND_LENGTH: usize = 32 + 8;

pub(super) struct Entry<'a> {
    pub compact: &'a [u8],
    pub prefix: usize,
    pub anchor: Option<&'a [u8]>,
}

impl Entry<'_> {
    /// Check every preimage, including repeated CL-only UPDATEs.
    pub fn check_publication(&self, row: &ReplayInputs, published: &mut [u8; 32]) -> Result<()> {
        let plan = row.body.context.publication_plan;
        ensure!(
            self.anchor.is_some() == (*published != plan),
            "unexpected anchor extent"
        );
        if let Some(bytes) = self.anchor {
            let anchor = AnchorValue::from_ssz_bytes(bytes)
                .map_err(|_| anyhow::anyhow!("invalid AnchorSSZ"))?;
            ensure!(
                anchor.tree_hash_root().0 == plan,
                "anchor root differs from plan"
            );
        }
        if row.header.kind == NORMAL {
            *published = plan;
        }
        Ok(())
    }
}

pub(super) struct Segment<'a> {
    pub records: Vec<Entry<'a>>,
    pub expanded: usize,
}

/// Check the entire decompressed segment before any candidate decoding.
/// The speculative Published cursor is private to this pass.
pub(super) fn preflight(
    raw: &[u8],
    count: u32,
    mut published: [u8; 32],
    limit: usize,
) -> Result<Segment<'_>> {
    ensure!(count != 0, "empty segment");
    let mut records = Vec::new();
    let mut previous = None;
    let mut rest = raw;
    let mut total = 0usize;
    for _ in 0..count {
        let (length, after) = rest
            .split_at_checked(4)
            .context("truncated record length")?;
        let len = u32::from_le_bytes(length.try_into()?) as usize;
        ensure!(
            (1..=MAX_RECORD_BYTES).contains(&len),
            "invalid record extent"
        );
        let (bytes, tail) = after
            .split_at_checked(len)
            .context("invalid record extent")?;
        rest = tail;
        let context = match previous {
            None => FIRST + 32,
            Some(NORMAL) => 32,
            _ => 0,
        };
        let mut prefix = COMMON + context;
        let mut offset = ReplayInputs::auction_ssz_bytes();
        let mut locator = None;
        match bytes[0] {
            VALIDATOR => {
                prefix += HASH_AND_LENGTH;
                offset = ReplayInputs::minimum_ssz_bytes();
            }
            NORMAL => prefix += BID,
            NO_REVEAL => prefix += BID + HASH_AND_LENGTH,
            INVALID_PAYLOAD => {
                prefix += BID + HASH_AND_LENGTH;
                let predicate = *bytes.get(prefix).context("missing predicate")?;
                ensure!(
                    (INVALID_CANDIDATE_SSZ..=INVALID_TRANSACTION).contains(&predicate),
                    "invalid predicate"
                );
                prefix += 1;
                if predicate == INVALID_KEY_REVEAL {
                    // Index and stage bounds are known before opening the
                    // candidate. Its actual reveal count is checked on restore.
                    let size = KeyRevealFaultLocator::ssz_fixed_len();
                    let encoded = bytes
                        .get(prefix..prefix + size)
                        .context("truncated compact prefix")?;
                    ensure!(
                        KeyRevealFaultLocator::from_ssz_bytes(encoded).is_ok_and(|f| f.valid()),
                        "invalid key reveal fault locator"
                    );
                    locator = KeyRevealFaultLocator::from_ssz_bytes(encoded).ok();
                    prefix += size;
                    offset += size;
                }
            }
            _ => anyhow::bail!("unknown compact tag"),
        }
        let n = len
            .checked_sub(prefix)
            .context("truncated compact prefix")?;
        ensure!(
            bytes[0] == INVALID_PAYLOAD || (bytes[0] == NO_REVEAL) == (n == 0),
            "invalid compact tail"
        );
        ensure!(n <= MAX_RECORD_BYTES - offset, "oversized replay record");
        let mut fields = Fields(&bytes[context + BEFORE_PLAN..]);
        let plan: [u8; 32] = fields.take()?;
        let max_candidate_bytes = fields.u()?;
        ensure!(
            (MIN_CANDIDATE_BYTES..=MAX_CANDIDATE_BYTES).contains(&max_candidate_bytes),
            "invalid compact context"
        );
        ensure!(n as u64 <= max_candidate_bytes, "oversized compact tail");
        let reserved = if matches!(bytes[0], INVALID_PAYLOAD | NO_REVEAL) {
            let start = COMMON + context + BID - 3 * 8;
            let length = u64::from_le_bytes(bytes[start..start + 8].try_into()?);
            ensure!(
                (1..=max_candidate_bytes).contains(&length),
                "invalid candidate descriptor"
            );
            if bytes[0] == INVALID_PAYLOAD {
                invalid_extent(
                    bytes[COMMON + context + BID + HASH_AND_LENGTH],
                    locator.as_ref(),
                    length,
                    n,
                    metis_protocol::normal::MIN_TRANSACTIONS,
                )?;
                n.max(usize::try_from(length)?)
            } else {
                n
            }
        } else {
            n
        };
        let anchor = if plan == published {
            None
        } else {
            let (input, after) = rest
                .split_at_checked(AnchorValue::ssz_fixed_len())
                .context("truncated UPDATE anchor")?;
            rest = after;
            Some(input)
        };
        if matches!(bytes[0], VALIDATOR | NORMAL) {
            published = plan;
        }
        total = total
            .checked_add(4 + offset + reserved + anchor.map_or(0, <[u8]>::len))
            .context("expanded size overflow")?;
        ensure!(total <= limit, "segment expanded byte budget exceeded");
        previous = Some(bytes[0] & KIND_MASK);
        records.push(Entry {
            compact: bytes,
            prefix,
            anchor,
        });
    }
    ensure!(rest.is_empty(), "trailing record bytes");
    Ok(Segment {
        records,
        expanded: total,
    })
}

struct Fields<'a>(&'a [u8]);
impl Fields<'_> {
    fn take<const N: usize>(&mut self) -> Result<[u8; N]> {
        let (v, rest) = self
            .0
            .split_at_checked(N)
            .context("truncated compact field")?;
        self.0 = rest;
        Ok(v.try_into()?)
    }
    fn u(&mut self) -> Result<u64> {
        Ok(u64::from_le_bytes(self.take()?))
    }
    fn byte(&mut self) -> Result<u8> {
        Ok(self.take::<1>()?[0])
    }
}

pub(super) struct Link {
    network: [u8; 32],
    normal: bool,
    parent: Head,
}

impl Link {
    pub fn next(row: &ReconstructedReplay) -> Result<Self> {
        let r = row.inputs();
        let h = &r.header;
        let p = &r.body.context.parent;
        let normal = h.kind == NORMAL;
        Ok(Self {
            network: h.network_instance_id,
            normal,
            parent: Head {
                h: h.height,
                e: p.e
                    .checked_add(u64::from(normal))
                    .context("execution height overflow")?,
                time: h.time,
                block_id: row.block_id(),
                consensus_root: h.consensus_root,
                execution_hash: h.execution_hash,
                execution_root: p.execution_root,
            },
        })
    }
}

pub(super) fn restore(
    raw: &[u8],
    prefix: usize,
    first: bool,
    previous: Option<&Link>,
    approved: Option<ReplaySchedule<'_>>,
) -> Result<ReconstructedReplay> {
    let (fields, tail) = raw.split_at(prefix);
    let mut f = Fields(fields);
    let tag = f.byte()?;
    let (network, height, parent) = if first {
        let network = f.take()?;
        let height = f.u()?;
        let parent = Head {
            h: height.checked_sub(1).context("zero compact height")?,
            block_id: f.take()?,
            e: f.u()?,
            time: f.u()?,
            consensus_root: f.take()?,
            execution_hash: f.take()?,
            execution_root: f.take()?,
        };
        if let Some(link) = previous {
            let mut expected = link.parent.clone();
            if link.normal {
                expected.execution_root = parent.execution_root
            }
            ensure!(
                link.network == network && expected == parent,
                "discontinuous segment parent"
            );
        }
        (network, height, parent)
    } else {
        let link = previous.context("missing coding predecessor")?;
        let mut p = link.parent.clone();
        if link.normal {
            p.execution_root = f.take()?;
        }
        (
            link.network,
            p.h.checked_add(1).context("height overflow")?,
            p,
        )
    };
    let validator_key_id = f.take()?;
    let open_time = f.u()?;
    let execution_time = f.u()?;
    let schedule = approved.unwrap_or_else(|| ReplaySchedule::client(network.into()));
    ensure!(
        network == schedule.network().0,
        "unexpected compact network"
    );
    let rules = schedule.open_rules(execution_time)?;
    let parent_id = parent.block_id;
    let context = BuildContext {
        validator_key_id,
        network_instance_id: network,
        protocol_version: rules.protocol_version,
        parent,
        height,
        open_time,
        execution_time,
        pacing: RESULT_PACING_SECONDS,
        publication_plan: f.take()?,
        max_candidate_bytes: f.u()?,
    };
    let mut header = Header {
        network_instance_id: network,
        kind: tag & KIND_MASK,
        height,
        time: 0,
        execution_time,
        parent_id,
        consensus_root: f.take()?,
        execution_hash: [0; 32],
        body_root: [0; 32],
    };
    let production = if tag == VALIDATOR {
        header.execution_hash = f.take()?;
        header.time = f.u()?;
        Production::Validator(ValidatorProduction { payload: [0; 32] })
    } else {
        let attempt = f.u()?;
        let bid = Bid {
            sequencer_index: f.u()?,
            amount: f.u()?,
            sequencer_key_id: f.take()?,
            execution_hash: f.take()?,
            auction_id: [0; 32],
            payload: [0; 32],
        };
        let (original_length, original_hash) = if matches!(tag, NO_REVEAL | INVALID_PAYLOAD) {
            (f.u()?, f.take()?)
        } else {
            (0, [0; 32])
        };
        let descriptor = ObjectDescriptor {
            object_type: CANDIDATE_OBJECT,
            codec_version: NATIVE_SSZ,
            original_length,
            original_hash,
        };
        let selection = Selection {
            signed_time: f.u()?,
            reveal_deadline: 0,
            auction_id: [0; 32],
            winning_bid: [0; 32],
        };
        let decision_window_start = f.u()?;
        header.time = f.u()?;
        let predicate = if tag == INVALID_PAYLOAD { f.byte()? } else { 0 };
        let evidence = if predicate == INVALID_KEY_REVEAL {
            DecisionEvidence::Fault(KeyRevealFaultLocator {
                index: f.byte()?,
                stage: f.byte()?,
            })
        } else {
            DecisionEvidence::None([])
        };
        Production::Auction(AuctionProduction {
            attempt,
            bid_deadline: 0,
            selection_deadline: 0,
            reveal_window: 0,
            bid,
            descriptor,
            selection,
            decision_window_start,
            predicate,
            evidence,
        })
    };
    ensure!(f.0.is_empty(), "unconsumed compact prefix");
    let original_input = CandidateBytes::new(tail.to_vec())
        .map_err(|_| anyhow::anyhow!("candidate exceeds native limit"))?;
    ReplayInputs {
        header,
        body: ResultBody {
            context,
            production,
        },
        original_input,
    }
    .reconstruct(schedule)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::manifest::{MAX_BATCH_BYTES, visit_proven_stream};
    use alloy_primitives::{B256, Bytes};
    use metis_protocol::normal::ReplayRecord;
    use serde::Deserialize;
    use ssz::Encode;

    #[derive(Deserialize)]
    struct Anchor {
        root: B256,
        ssz: Bytes,
    }
    #[derive(Deserialize)]
    #[serde(rename_all = "camelCase")]
    struct Retry {
        height: u64,
        kind: u8,
        parent: usize,
        plan: usize,
        published: usize,
        anchor_bytes: usize,
        ssz: Bytes,
    }
    #[derive(Deserialize)]
    #[serde(rename_all = "camelCase")]
    struct Vectors {
        anchors: Vec<Anchor>,
        retries: Vec<Retry>,
        retry_streams: [Bytes; 3],
    }

    // H102 ends the first Batch. H103 must carry the same UPDATE a third time.
    #[test]
    fn cross_batch_publication_retries() -> Result<()> {
        let Vectors {
            anchors,
            retries,
            retry_streams,
        } = serde_json::from_str(include_str!("../../../spec/testvectors/da/anchor.json"))?;
        assert_eq!(retries.len(), 6);
        let batches = [&retries[..2], &retries[2..5], &retries[5..]];
        let mut published = anchors[0].root.0;
        let mut charged = 0;
        for (stream, batch) in retry_streams.iter().zip(batches) {
            let mut count = 0;
            visit_proven_stream(stream, published.into(), MAX_BATCH_BYTES, |row, anchor| {
                let step = &batch[count];
                count += 1;
                assert_eq!(row.header.height, step.height);
                assert_eq!(row.header.kind, step.kind);
                assert_eq!(row.body.context.parent.h, step.height - 1);
                assert_eq!(published, anchors[step.parent].root.0);
                let plan = row.body.context.publication_plan;
                assert_eq!(plan, anchors[step.plan].root.0);
                assert_eq!(row.as_ssz_bytes().as_slice(), &step.ssz[..]);
                let expected = (plan != published).then_some(&anchors[step.plan].ssz[..]);
                assert_eq!(anchor, expected);
                let size = anchor.map_or(0, <[u8]>::len);
                assert_eq!(size, step.anchor_bytes);
                charged += size;
                if row.header.kind == 1 {
                    published = plan;
                }
                assert_eq!(published, anchors[step.published].root.0);
                Ok(())
            })?;
            assert_eq!(count, batch.len());
        }
        assert_eq!(charged, 1008);

        // Isolate preflight framing and cursor rules using minimal record bodies.
        let mut row =
            ReplayRecord::decode_canonical(include_bytes!("../../../spec/testvectors/normal.ssz"))?
                .replay_inputs();
        let mut published = anchors[0].root.0;
        let mut charged = 0;
        for batch in batches {
            let mut body = vec![];
            let mut prev = None;
            for step in batch {
                let context = match prev {
                    None => 184,
                    Some(1) => 32,
                    _ => 0,
                };
                let mut record = vec![0u8; context + 121 + 112];
                record[0] = step.kind;
                record[context + 49..context + 81].copy_from_slice(&anchors[step.plan].root.0);
                record[context + 81..context + 89].copy_from_slice(&(1u64 << 20).to_le_bytes());
                match step.kind {
                    1 => record.push(0),
                    2 => {
                        record[context + 209..context + 217].copy_from_slice(&1u64.to_le_bytes());
                        record.extend_from_slice(&[0; 40]);
                    }
                    3 => {
                        record[context + 209..context + 217].copy_from_slice(&1u64.to_le_bytes());
                        record.extend_from_slice(&[1; 40]);
                        record.push(INVALID_CANDIDATE_SSZ);
                    }
                    _ => unreachable!(),
                }
                body.extend_from_slice(&(record.len() as u32).to_le_bytes());
                body.extend(record);
                if step.anchor_bytes != 0 {
                    body.extend_from_slice(&anchors[step.plan].ssz);
                }
                prev = Some(step.kind);
            }
            let segment = preflight(&body, batch.len() as u32, published, usize::MAX)?;
            for (entry, step) in segment.records.iter().zip(batch) {
                assert_eq!(published, anchors[step.parent].root.0);
                row.header.height = step.height;
                row.header.kind = step.kind;
                row.body.context.publication_plan = anchors[step.plan].root.0;
                entry.check_publication(&row, &mut published)?;
                let size = entry.anchor.map_or(0, <[u8]>::len);
                assert_eq!(size, step.anchor_bytes);
                assert_eq!(published, anchors[step.published].root.0);
                charged += size;
            }
        }
        assert_eq!(charged, 1008);
        Ok(())
    }
}
