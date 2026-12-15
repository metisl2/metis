#[test]
fn bench_signed_range() -> Result<()> {
    use anyhow::Context;
    use std::time::{Duration, Instant};
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors/requests");
    let mut files = std::fs::read_dir(dir)?
        .map(|e| e.unwrap().path())
        .filter(|p| p.extension().is_some_and(|e| e == "gz"))
        .collect::<Vec<_>>();
    files.sort();
    let authority: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/genesis/authority.json"))?;
    let evidence: serde_json::Value =
        serde_json::from_str(include_str!("../../../spec/genesis/evidence.json"))?;
    let start = metis_protocol::l1::authenticate(&authority, &evidence)?;
    let mut total = Duration::ZERO;
    let mut normal = Duration::ZERO;
    let mut busy = Duration::ZERO;
    let (mut n, mut nn, mut nb, mut ntx) = (0, 0, 0, 0);
    let mut heads = Vec::new();
    for path in &files {
        let history: serde_json::Value =
            serde_json::from_reader(flate2::read::GzDecoder::new(std::fs::File::open(path)?))?;
        let mut id: replay::GenesisIdentity =
            serde_json::from_str(include_str!("../../../spec/genesis/manifest.json"))?;
        id.upgrades = serde_json::from_value(history["HubUpgrades"].clone())?;
        let mut head = genesis_head(&history["Genesis"], start.time)?;
        head.e = history["ExecutionGenesis"].as_u64().unwrap_or(0);
        let mut range =
            replay::RangeReplay::from_genesis(head, id, None, authority.clone(), &evidence)?;
        for step in history["Steps"].as_array().unwrap() {
            let raw =
                |key: &str| -> Result<Bytes> { Ok(serde_json::from_value(step[key].clone())?) };
            let record = raw("Record")?;
            let r = ReplayRecord::from_ssz_bytes(&record).unwrap();
            let witness = raw("Witness")?;
            let code: Vec<Bytes> =
                serde_json::from_value::<Option<Vec<Bytes>>>(step["ReleaseCode"].clone())?
                    .unwrap_or_default();
            let (header, requests) = if r.header.kind == 1 {
                (
                    raw("Header")?,
                    serde_json::from_value::<Option<Vec<Bytes>>>(step["Requests"].clone())?
                        .unwrap_or_default(),
                )
            } else if path.ends_with("TestRecommittedBeneficiary.json.gz") && r.header.height == 2 {
                (raw("CandidateHeader")?, vec![])
            } else {
                (Bytes::new(), vec![])
            };
            let t = Instant::now();
            let out = range.advance(&record, &witness, &header, &requests, &code, None);
            let elapsed = t.elapsed();
            let out = out.with_context(|| format!("{} H{}", path.display(), r.header.height))?;
            assert_eq!(range.head().consensus_root, r.header.consensus_root);
            total += elapsed;
            n += 1;
            if let Some(block) = out {
                normal += elapsed;
                nn += 1;
                if !block.results.is_empty() {
                    busy += elapsed;
                    nb += 1;
                    ntx += block.results.len();
                }
            }
            heads.extend_from_slice(&range.head().block_id);
            heads.extend_from_slice(&range.head().execution_root);
            heads.extend_from_slice(&range.head().consensus_root);
        }
    }
    println!(
        "CHECK {} {} {} {} {} {}",
        files.len(),
        n,
        nn,
        nb,
        ntx,
        alloy_primitives::keccak256(heads)
    );
    for (name, t) in [("all", total), ("normal", normal), ("busy", busy)] {
        println!("BENCH {name} {}", t.as_nanos());
    }
    Ok(())
}
