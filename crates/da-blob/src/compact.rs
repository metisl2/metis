//! Segment-local field projection. Only the coding predecessor resets at a seam.
use anyhow::{Context, Result, ensure};
use metis_protocol::{
    ReplaySchedule,
    key_reveal::KeyRevealFaultLocator,
    normal::{
        AuctionProduction, Bid, BuildContext, CandidateBytes, DecisionEvidence, Head, Header,
        INVALID_CANDIDATE_SSZ, INVALID_EXECUTION_BLOCK_SIZE, INVALID_KEY_REVEAL, INVALID_PAYLOAD,
        MAX_CANDIDATE_BYTES, MAX_RECORD_BYTES, MIN_CANDIDATE_BYTES, NO_REVEAL, NORMAL, Production,
        RESULT_PACING_SECONDS, ReconstructedReplay, ReplayInputs, ResultBody, ScheduledOpen,
        Selection, ValidatorProduction,
    },
    payload::{CANDIDATE_OBJECT, NATIVE_SSZ, ObjectDescriptor},
};
use ssz::Decode;

// The low bits retain ResultHeader.Kind. Only NORMAL permits the Validator bit.
const KIND_MASK: u8 = 0b11;
const VALIDATOR: u8 = (1 << 2) | NORMAL;
// MaxCandidateBytes and ConsensusRoot close the common prefix.
const COMMON_SUFFIX: usize = 8 + 32;
const COMMON: usize = 1 + 2 * 32 + 2 * 8 + COMMON_SUFFIX;
const FIRST: usize = 4 * 32 + 3 * 8;
const BID: usize = 6 * 8 + 2 * 32;
const HASH_AND_LENGTH: usize = 32 + 8;

pub(super) struct Segment<'a> {
    pub records: Vec<(&'a [u8], usize)>,
    pub expanded: usize,
}

/// The framing layer has checked count, exhaustion and all LE32 extents.
pub(super) fn preflight(raw: &[u8], limit: usize) -> Result<Segment<'_>> {
    let mut records = Vec::new();
    let mut previous = None;
    let mut rest = raw;
    let mut total = 0usize;
    while !rest.is_empty() {
        let len = u32::from_le_bytes(rest[..4].try_into()?) as usize;
        let (bytes, tail) = rest[4..].split_at(len);
        rest = tail;
        let base = COMMON
            + match previous {
                None => FIRST + 32,
                Some(NORMAL) => 32,
                _ => 0,
            };
        let mut prefix = base;
        let mut offset = ReplayInputs::auction_ssz_bytes();
        match bytes[0] {
            VALIDATOR => {
                prefix += HASH_AND_LENGTH;
                offset = ReplayInputs::minimum_ssz_bytes();
            }
            NORMAL => prefix += BID,
            NO_REVEAL => prefix += BID + HASH_AND_LENGTH,
            INVALID_PAYLOAD => {
                prefix += BID;
                let predicate = *bytes.get(prefix).context("missing predicate")?;
                ensure!(
                    (INVALID_CANDIDATE_SSZ..=INVALID_EXECUTION_BLOCK_SIZE).contains(&predicate),
                    "invalid predicate"
                );
                prefix += 1;
                if predicate == INVALID_KEY_REVEAL {
                    // Index and stage bounds are known before opening the
                    // candidate. Its actual reveal count is checked on restore.
                    let size = KeyRevealFaultLocator::ssz_fixed_len();
                    let locator = bytes
                        .get(prefix..prefix + size)
                        .context("truncated compact prefix")?;
                    ensure!(
                        KeyRevealFaultLocator::from_ssz_bytes(locator).is_ok_and(|f| f.valid()),
                        "invalid key reveal fault locator"
                    );
                    prefix += size;
                    offset += size;
                }
            }
            _ => anyhow::bail!("unknown compact tag"),
        }
        let n = len
            .checked_sub(prefix)
            .context("truncated compact prefix")?;
        ensure!((bytes[0] == NO_REVEAL) == (n == 0), "invalid compact tail");
        ensure!(n <= MAX_RECORD_BYTES - offset, "oversized replay record");
        let max_candidate_bytes = Fields(&bytes[base - COMMON_SUFFIX..]).u()?;
        ensure!(
            (MIN_CANDIDATE_BYTES..=MAX_CANDIDATE_BYTES).contains(&max_candidate_bytes),
            "invalid compact context"
        );
        ensure!(n as u64 <= max_candidate_bytes, "oversized compact tail");
        total = total
            .checked_add(4 + offset + n)
            .context("expanded size overflow")?;
        ensure!(total <= limit, "segment expanded byte budget exceeded");
        previous = Some(bytes[0] & KIND_MASK);
        records.push((bytes, prefix));
    }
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
    let open = ScheduledOpen::new(schedule, execution_time)?;
    let parent_id = parent.block_id;
    let context = BuildContext {
        validator_key_id,
        network_instance_id: network,
        protocol_version: open.version(),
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
        let (original_length, original_hash) = if tag == NO_REVEAL {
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
    .reconstruct(open)
}
