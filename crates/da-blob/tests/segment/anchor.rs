use super::{common, opening, project};
#[path = "../../../test-support/archive.rs"]
mod archive;

use alloy_primitives::{B256, Bytes, Keccak256, keccak256};
use anyhow::Result;
use metis_da_blob::{
    CAPACITY, blob_versioned_hash,
    manifest::{
        BatchManifest, PublishedOpening, ReplayAccumulator, blob_hash_root, visit_proven_stream,
    },
};
use metis_protocol::{
    DACodecVersion,
    l1::AnchorValue,
    normal::{ReplayInputs, ReplayRecord},
};
use ruzstd::encoding::{CompressionLevel, compress_to_vec};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use ssz::{Decode, Encode};
use std::collections::{BTreeMap, BTreeSet};
use tree_hash::TreeHash;

#[derive(Deserialize)]
struct Anchor {
    root: B256,
    ssz: Bytes,
}
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Record {
    height: u64,
    plan: B256,
    parent: B256,
    published: B256,
    applied: B256,
    block: B256,
    auth: Vec<B256>,
    record_hash: B256,
    anchor_bytes: usize,
    first: Bytes,
    next: Bytes,
}
#[derive(Deserialize)]
struct Segment {
    count: usize,
    q: usize,
    r: usize,
}
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Batch {
    start: usize,
    end: usize,
    segments: Vec<Segment>,
    hash: B256,
    #[serde(rename = "L")]
    length: usize,
    #[serde(rename = "Q")]
    raw: usize,
    #[serde(rename = "R")]
    expanded: usize,
    replay_commitment: B256,
    auth_list_commitment: B256,
}
#[derive(Deserialize)]
struct Layout {
    cuts: String,
    batches: Vec<Batch>,
}
#[derive(Deserialize)]
struct InvalidEntry {
    name: String,
    parent: B256,
    stream: Bytes,
}
#[derive(Deserialize)]
struct Vectors {
    invalid: Vec<InvalidEntry>,
    anchors: Vec<Anchor>,
    records: Vec<Record>,
    layouts: Vec<Layout>,
}

struct Source {
    vectors: Vectors,
    rows: Vec<ReplayInputs>,
}

impl Source {
    fn load() -> Result<Self> {
        let vectors: Vectors =
            serde_json::from_str(include_str!("../../../../spec/testvectors/da/anchor.json"))?;
        let fixture =
            archive::Fixture::open("../../spec/testvectors/source-history.tar.gz".into(), None)?;
        assert_eq!(
            (
                vectors.anchors.len(),
                vectors.records.len(),
                vectors.layouts.len()
            ),
            (3, 5, 81)
        );
        let mut rows = vec![];
        let mut prior = None;
        let mut published = vectors.anchors[0].root;
        let mut applied = published;
        for a in &vectors.anchors {
            assert_eq!(a.ssz.len(), 252);
            assert_eq!(
                AnchorValue::from_ssz_bytes(&a.ssz)
                    .unwrap()
                    .tree_hash_root(),
                a.root
            );
        }
        for rec in &vectors.records {
            let signed = fixture.read(&format!("{}.ssz", rec.height))?;
            let row = ReplayRecord::decode_canonical(&signed)?.replay_inputs();
            let full = row.as_ssz_bytes();
            let row = row.public_projection()?;
            let raw = row.as_ssz_bytes();
            let first = u32::from_le_bytes(signed[..4].try_into()?) as usize;
            let end = u32::from_le_bytes(signed[4..8].try_into()?) as usize;
            assert_eq!(full, &signed[first..end]);
            assert_eq!(raw, if full[32] == 3 { &full[..804] } else { &full });
            assert_eq!((row.header.height, rec.parent), (rec.height, published));
            assert_eq!(rec.plan.0, row.body.context.publication_plan);
            let mut digest = Keccak256::new();
            digest.update(keccak256(b"METIS_REPLAY_RECORD_V1"));
            digest.update(rec.height.to_be_bytes());
            digest.update((raw.len() as u32).to_be_bytes());
            digest.update(&raw);
            assert_eq!(digest.finalize(), rec.record_hash);
            assert_eq!(
                row.public_auth_roots()?,
                rec.auth.iter().map(|r| r.0).collect::<Vec<_>>()
            );
            assert_eq!(
                rec.anchor_bytes,
                if rec.plan == published { 0 } else { 252 }
            );
            for (p, code) in [(None, &rec.first), (prior, &rec.next)] {
                let mut expected = code.to_vec();
                expected.extend_from_slice(&row.original_input);
                assert!(project(&raw, p) == expected);
            }
            prior = Some(row.header.kind);
            if row.header.kind == 1 {
                applied = published;
                published = rec.plan
            }
            assert_eq!((rec.published, rec.applied), (published, applied));
            rows.push(row);
        }
        Ok(Self { vectors, rows })
    }
    fn anchor(&self, i: usize) -> Option<&[u8]> {
        let row = &self.vectors.records[i];
        (row.anchor_bytes != 0).then(|| {
            self.vectors
                .anchors
                .iter()
                .find(|a| a.root == row.plan)
                .unwrap()
                .ssz
                .as_ref()
        })
    }
    fn batch(&self, start: usize, end: usize) -> &Batch {
        self.vectors
            .layouts
            .iter()
            .flat_map(|l| &l.batches)
            .find(|b| b.start == start && b.end == end && b.segments.len() == 1)
            .unwrap()
    }
    fn manifest(&self, b: &Batch) -> BatchManifest {
        let first = &self.rows[b.start - 1].header;
        BatchManifest {
            network_instance_id: first.network_instance_id.into(),
            da_codec_version: DACodecVersion::V1,
            auth_list_commitment: b.auth_list_commitment,
            start_height: first.height,
            end_height: b.end as u64,
            start_execution_time: first.execution_time,
            end_execution_time: self.rows[b.end - 1].header.execution_time,
            parent_block_id: first.parent_id.into(),
            last_block_id: self.vectors.records[b.end - 1].block,
            replay_commitment: b.replay_commitment,
            encoded_length: b.length as u64,
            blob_hashes_root: B256::ZERO,
        }
    }
    // Assemble only independently generated compact prefixes, signed tails and
    // complete preimages. No production encoder is used to decide any extent.
    fn segment(&self, start: usize, count: usize, omit: bool) -> (Vec<u8>, usize) {
        let mut raw = vec![];
        let mut expanded = 0;
        for i in start..start + count {
            let rec = &self.vectors.records[i];
            let prefix = if i == start { &rec.first } else { &rec.next };
            let row = &self.rows[i];
            let length = prefix.len() + row.original_input.len();
            raw.extend((length as u32).to_le_bytes());
            raw.extend_from_slice(prefix);
            raw.extend_from_slice(&row.original_input);
            expanded += 4 + row.expanded_size().unwrap();
            if !omit && let Some(a) = self.anchor(i) {
                raw.extend(a);
                expanded += a.len();
            }
        }
        (raw, expanded)
    }
    fn prove(&self, b: &Batch, stream: &[u8], proof: &PublishedOpening) -> Result<usize> {
        let mut m = self.manifest(b);
        let blobs = stream
            .chunks(CAPACITY)
            .map(common::pack_blob)
            .collect::<Vec<_>>();
        let hashes = blobs
            .iter()
            .map(blob_versioned_hash)
            .collect::<Result<Vec<_>>>()?;
        m.encoded_length = stream.len() as u64;
        m.blob_hashes_root = blob_hash_root(&hashes);
        let mut visits = 0;
        let result = m.bind_replay(m.id(), (&hashes, &blobs), proof, b.expanded, |row| {
            assert!(row.as_ssz_bytes() == self.rows[b.start - 1 + visits].as_ssz_bytes());
            visits += 1;
            Ok(())
        });
        if result.is_err() {
            assert_eq!(visits, 0)
        }
        assert_eq!(result?, m.statement());
        Ok(visits)
    }
}
fn segment(count: usize, raw: &[u8], compressed: bool) -> Vec<u8> {
    let data = if compressed {
        compress_to_vec(raw, CompressionLevel::Fastest)
    } else {
        raw.to_vec()
    };
    let mut s = u16::from(compressed).to_le_bytes().to_vec();
    s.extend((count as u32).to_le_bytes());
    s.extend((raw.len() as u64).to_le_bytes());
    s.extend((data.len() as u64).to_le_bytes());
    s.extend(data);
    s
}
fn frame(segments: &[u8]) -> Vec<u8> {
    let mut stream = (segments.len() as u32).to_le_bytes().to_vec();
    stream.extend(segments);
    stream.extend(0u32.to_le_bytes());
    stream
}

#[test]
fn all_anchor_layouts() -> Result<()> {
    let src = Source::load()?;
    let mut layouts = BTreeSet::new();
    let mut unique = BTreeMap::new();
    for layout in &src.vectors.layouts {
        assert!(layouts.insert(&layout.cuts));
        let mut cuts = String::new();
        let mut charged = 0;
        let mut i = 0;
        for b in &layout.batches {
            if i > 0 {
                cuts.push('2')
            }
            assert_eq!(b.start, i + 1);
            let (mut q, mut r) = (8, 8);
            let mut segments = vec![];
            for (j, s) in b.segments.iter().enumerate() {
                if j > 0 {
                    cuts.push('1')
                }
                cuts.push_str(&"0".repeat(s.count - 1));
                let (raw, expanded) = src.segment(i, s.count, false);
                assert_eq!((raw.len(), expanded), (s.q, s.r));
                q += raw.len();
                r += expanded;
                segments.extend(segment(s.count, &raw, false));
                charged += (i..i + s.count)
                    .map(|n| src.vectors.records[n].anchor_bytes)
                    .sum::<usize>();
                i += s.count;
            }
            let stream = frame(&segments);
            assert_eq!(
                (i, stream.len(), q, r),
                (b.end, b.length, b.raw, b.expanded)
            );
            assert_eq!(Sha256::digest(&stream).as_slice(), b.hash.as_slice());
            let m = src.manifest(b);
            // Identical Batches recur across cuts. Verify every distinct stream
            // against its complete corresponding Replay and AuthList folds.
            if let Some(prev) = unique.insert(b.hash, m.clone()) {
                assert_eq!(prev, m);
                continue;
            }
            let mut acc = ReplayAccumulator::new(&m)?;
            let mut at = b.start - 1;
            let first = &src.rows[at].body.context;
            let proof = opening(first.parent.consensus_root.into());
            assert_eq!(
                proof.parent_published_anchor_root,
                src.vectors.records[at].parent
            );
            proof.verify(m.network_instance_id, first.parent.consensus_root)?;
            let keys = visit_proven_stream(
                &stream,
                proof.parent_published_anchor_root,
                r,
                |row, input| {
                    assert!(row.as_ssz_bytes() == src.rows[at].as_ssz_bytes());
                    assert_eq!(input, src.anchor(at));
                    acc.push_replay(&row)?;
                    at += 1;
                    Ok(())
                },
            )?;
            assert!(keys.is_empty());
            assert_eq!(at, b.end);
            assert_eq!(acc.finish()?, b.replay_commitment);
        }
        assert_eq!((cuts, i, charged), (layout.cuts.clone(), 5, 1008));
    }
    assert_eq!(unique.len(), 57);
    Ok(())
}

#[test]
fn preflight_and_opening() -> Result<()> {
    let src = Source::load()?;
    let cases = [
        ("missing retry preimage", "truncated UPDATE anchor"),
        ("truncated retry preimage", "truncated UPDATE anchor"),
        ("anchor inside compact length", "invalid compact tail"),
        ("extra UPDATE byte", "trailing record bytes"),
        ("preimage on INHERIT", "trailing record bytes"),
    ];
    assert_eq!(src.vectors.invalid.len(), cases.len());
    for (name, reason) in cases {
        let bad = src
            .vectors
            .invalid
            .iter()
            .find(|bad| bad.name == name)
            .unwrap_or_else(|| panic!("missing {name}"));
        let err = visit_proven_stream(&bad.stream, bad.parent, usize::MAX, |_, _| {
            panic!("delivered {name}")
        })
        .err()
        .unwrap_or_else(|| panic!("accepted {name}"));
        assert_eq!(err.to_string(), reason, "{name}");
    }
    let parent = src.vectors.records[0].parent;
    let no_visit = |s: &[u8], limit| {
        assert!(
            visit_proven_stream(s, parent, limit, |_, _| panic!("visited failing segment"))
                .is_err()
        )
    };
    let (mut two, _) = src.segment(0, 2, false);
    for cut in 1..=252 {
        no_visit(
            &frame(&segment(2, &two[..two.len() - cut], false)),
            usize::MAX,
        )
    }
    two.push(0);
    no_visit(&frame(&segment(2, &two, false)), usize::MAX);
    two.pop();
    let bytes = u32::from_le_bytes(two[..4].try_into()?);
    two[..4].copy_from_slice(&(bytes + 252).to_le_bytes());
    no_visit(&frame(&segment(2, &two, true)), usize::MAX);
    let (all, _) = src.segment(0, 5, false);
    let b = src.batch(1, 5);
    no_visit(&frame(&segment(5, &all, false)), b.expanded - 1);
    let proof = opening(src.rows[0].body.context.parent.consensus_root.into());
    assert_eq!(src.prove(b, &frame(&segment(5, &all, true)), proof)?, 5);
    let net = src.manifest(b).network_instance_id;
    let cl = src.rows[0].body.context.parent.consensus_root;
    for prefix in [0, 31, 32, proof.proof.len() - 1] {
        let mut bad = proof.clone();
        bad.proof = bad.proof.slice(..prefix);
        assert!(bad.verify(net, cl).is_err());
    }
    let mut bad = proof.clone();
    let mut extended = bad.proof.to_vec();
    extended.push(0);
    bad.proof = extended.into();
    assert!(bad.verify(net, cl).is_err());
    assert!(proof.verify(B256::ZERO, cl).is_err());
    assert!(
        proof
            .verify(net, src.rows[1].body.context.parent.consensus_root)
            .is_err()
    );
    let (mut one, _) = src.segment(1, 1, false);
    let second = opening(src.rows[1].body.context.parent.consensus_root.into());
    assert_eq!(
        src.prove(src.batch(2, 2), &frame(&segment(1, &one, false)), second)?,
        1
    );
    let last = one.len() - 1;
    one[last] ^= 1;
    assert!(
        src.prove(src.batch(2, 2), &frame(&segment(1, &one, false)), second)
            .unwrap_err()
            .to_string()
            .contains("anchor root")
    );
    // Forging P=B after CL-only H2 would make two missing UPDATEs appear
    // consistent even with self-consistent KZG, Replay and AuthList roots.
    let b = src.batch(3, 4);
    let (raw, expanded) = src.segment(2, 2, true);
    assert_eq!(expanded + 8 + 504, b.expanded);
    let s = frame(&segment(2, &raw, true));
    let proof = opening(src.rows[2].body.context.parent.consensus_root.into());
    let mut forged = proof.clone();
    forged.parent_published_anchor_root = src.vectors.records[2].plan;
    visit_proven_stream(
        &s,
        forged.parent_published_anchor_root,
        b.expanded,
        |_, a| {
            assert!(a.is_none());
            Ok(())
        },
    )?;
    assert!(
        src.prove(b, &s, &forged)
            .unwrap_err()
            .to_string()
            .contains("Published proof")
    );
    assert!(src.prove(b, &s, proof).is_err());
    Ok(())
}
