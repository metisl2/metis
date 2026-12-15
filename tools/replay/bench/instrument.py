"""Instrument only the temporary execution-stf copy created by run.sh."""
from pathlib import Path
import sys

bench = Path(__file__).resolve().parent
if Path.cwd() == bench.parents[2]:
    sys.exit("run via run.sh in a temporary workspace")
crate = Path("crates/execution-stf")
normal = crate / "tests/normal.rs"
test = (bench / "range.rs").read_text()
if sys.argv[1] == "sparse":
    test = test.replace("let t = Instant::now();", """
            println!("STEP {} {}", path.file_name().unwrap().to_str().unwrap(), r.header.height);
            let t = Instant::now();""")
normal.write_text(normal.read_text() + test)
if sys.argv[1] != "sparse":
    (crate / "tests/crypto.rs").write_bytes((bench / "crypto.rs").read_bytes())
    sys.exit()

trie = Path.cwd().parent / "upstream/crates/trie"
manifest = crate / "Cargo.toml"
manifest.write_text(manifest.read_text().replace("[dependencies]", f"""[dependencies]
reth-trie-sparse = {{ path = "{trie}/sparse", default-features = false, features = ["std"] }}
reth-trie-common = {{ path = "{trie}/common" }}"""))
(crate / "src/sparse.rs").write_bytes((bench / "sparse.rs").read_bytes())
lib = crate / "src/lib.rs"
code = lib.read_text()
start = "fn materialize(&self) -> Result<EthTrie<MemoryDB>> {"
end = "        Ok(accounts)"
assert code.count(start) == code.count(end) == 1
code = code.replace(start, start + """
        let timer = std::time::Instant::now();
        let candidate = self.sparse_post_root();
        let sparse_ns = timer.elapsed().as_nanos();
        let timer = std::time::Instant::now();""")
code = code.replace(end, """
        let expected = accounts.root_hash()?;
        let eth_ns = timer.elapsed().as_nanos();
        if let Some(root) = candidate? {
            assert_eq!(root, expected);
            println!("ROOT {eth_ns} {sparse_ns}");
        }
""" + end)
lib.write_text(code + "\nmod sparse;\n")
