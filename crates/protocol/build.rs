// Embed every checked-in network registration in the client, in stable order.
// The node and the independent replay implementation consume the same files.
use std::{env, fs, path::PathBuf};

fn main() -> std::io::Result<()> {
    let networks = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../../spec/networks");
    println!("cargo:rerun-if-changed=../../spec/networks");
    let mut files = vec![];
    for entry in fs::read_dir(networks)? {
        let dir = entry?;
        if !dir.file_type()?.is_dir() {
            continue;
        }
        let path = dir.path().join("upgrades.json");
        if path.try_exists()? {
            files.push(format!("include_str!({path:?})"));
        }
    }
    files.sort();
    let output = PathBuf::from(env::var_os("OUT_DIR").unwrap()).join("networks.rs");
    fs::write(output, format!("&[{}]", files.join(",")))
}
