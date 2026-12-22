use anyhow::{Context, Result, ensure};
use flate2::read::GzDecoder;
use serde_json::Value;
use std::{
    fs,
    io::Read,
    path::{Path, PathBuf},
};

// Both replayers dispatch case-specific assertions by the Go test or production
// scenario name, independently of the on-disk encoding.
pub fn cases(directory: Option<PathBuf>) -> Result<Vec<(String, PathBuf)>> {
    let vectors = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../spec/testvectors");
    let directories = match directory {
        Some(dir) => vec![dir],
        None => vec![vectors.join("requests"), vectors.join("production")],
    };
    let mut files = Vec::new();
    for dir in directories {
        for entry in fs::read_dir(dir)? {
            let path = entry?.path();
            let filename = path.file_name().unwrap().to_string_lossy();
            let Some(name) = filename
                .strip_suffix(".json")
                .or_else(|| filename.strip_suffix(".json.gz"))
            else {
                continue;
            };
            // The commitment vector is independent of the signed histories.
            if name != "key-reveal-commitment" {
                files.push((name.to_owned(), path));
            }
        }
    }
    ensure!(!files.is_empty(), "no signed histories found");
    files.sort();
    Ok(files)
}

pub fn read(path: &Path) -> Result<Value> {
    let mut data = fs::read(path).with_context(|| format!("read {}", path.display()))?;
    if path.extension().is_some_and(|ext| ext == "gz") {
        let mut decoded = Vec::new();
        GzDecoder::new(&data[..]).read_to_end(&mut decoded)?;
        data = decoded;
    }
    serde_json::from_slice(&data).with_context(|| format!("parse {}", path.display()))
}
