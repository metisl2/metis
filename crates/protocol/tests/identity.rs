use std::{collections::HashMap, fmt::Write};

use metis_protocol::{Hash, NetworkInstanceID, ProtocolVersion};
use serde::Deserialize;

#[derive(Deserialize)]
struct Vectors {
    hashes: Vec<HashVector>,
    invalid_lengths: Vec<usize>,
    bindings: Vec<Binding>,
}

#[derive(Deserialize)]
struct HashVector {
    name: String,
    bytes: Vec<u8>,
    hex: String,
}

#[derive(Deserialize)]
struct Binding {
    network: String,
    #[serde(rename = "protocolVersion")]
    protocol_version: ProtocolVersion,
    same_network: bool,
    same_version: bool,
}

#[test]
fn identity_vectors() {
    let data = include_str!("../../../spec/testvectors/identity.json");
    let vectors: Vectors = serde_json::from_str(data).unwrap();
    let mut values = HashMap::new();
    for v in vectors.hashes {
        let h = Hash::try_from(v.bytes.as_slice()).unwrap();
        let mut hex = String::new();
        for byte in h.0 {
            write!(hex, "{byte:02x}").unwrap();
        }
        assert_eq!(hex, v.hex, "{}", v.name);
        values.insert(v.name, h);
    }
    for n in vectors.invalid_lengths {
        assert!(Hash::try_from(vec![0; n].as_slice()).is_err(), "length {n}");
    }
    let mut base = None;
    for b in vectors.bindings {
        let network = NetworkInstanceID(values[&b.network]);
        let version = b.protocol_version;
        let (base_network, base_version) = *base.get_or_insert((network, version));
        assert_eq!(network == base_network, b.same_network);
        assert_eq!(version == base_version, b.same_version);
    }
}
