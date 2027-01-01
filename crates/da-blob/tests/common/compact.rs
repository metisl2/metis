// Independent byte projection for signed fixture comparisons. Offsets refer
// to canonical replay SSZ, including the two union selectors.
pub fn project(r: &[u8], prior: Option<u8>) -> Vec<u8> {
    let tag = r[32] | (r[497] << 2);
    let offset = u32::from_le_bytes(r[189..193].try_into().unwrap()) as usize;
    let mut out = vec![tag];
    if prior.is_none() {
        for range in [0..32, 33..41, 57..89, 269..285, 317..381] {
            out.extend(&r[range]);
        }
    }
    if matches!(prior, None | Some(1)) {
        out.extend(&r[381..413]);
    }
    for range in [193..225, 421..437, 445..485, 489..497, 89..121] {
        out.extend(&r[range]);
    }
    if tag == 5 {
        out.extend(&r[121..153]);
        out.extend(&r[41..49]);
    } else {
        for range in [498..506, 594..610, 530..562, 642..674] {
            out.extend(&r[range]);
        }
        if tag == 2 {
            out.extend(&r[678..718]);
        }
        for range in [782..790, 798..806, 41..49] {
            out.extend(&r[range]);
        }
        if tag == 3 {
            out.push(r[806]);
            out.extend(&r[812..offset]);
        }
    }
    out.extend(&r[offset..]);
    out
}

pub fn uncompressed_stream(rows: &[Vec<u8>]) -> Vec<u8> {
    let mut body = vec![];
    for row in rows {
        body.extend((row.len() as u32).to_le_bytes());
        body.extend(row);
    }
    let mut stream = ((22 + body.len()) as u32).to_le_bytes().to_vec();
    stream.extend(0u16.to_le_bytes());
    stream.extend((rows.len() as u32).to_le_bytes());
    stream.extend((body.len() as u64).to_le_bytes().repeat(2));
    stream.extend(body);
    stream.extend(0u32.to_le_bytes());
    stream
}
