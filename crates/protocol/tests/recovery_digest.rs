use alloy_primitives::hex;
use metis_protocol::{Hash, SignedRecoveryNotice};
use serde::Deserialize;
use ssz::Decode;

#[derive(Deserialize)]
struct Vectors {
    cases: Vec<Case>,
}

#[derive(Deserialize)]
struct Case {
    name: String,
    signed_ssz: String,
    notice_id: String,
    sign_digest: String,
}

#[test]
fn unsigned_notice_digests() {
    let vectors: Vectors = serde_json::from_str(include_str!(
        "../../../spec/testvectors/recovery_digest.json"
    ))
    .unwrap();
    let domain = |s: &str| Hash(hex::decode(s).unwrap().try_into().unwrap());
    for case in vectors.cases {
        let signed =
            SignedRecoveryNotice::from_ssz_bytes(&hex::decode(case.signed_ssz).unwrap()).unwrap();
        let notice = signed.notice();
        assert_eq!(notice.id().0, domain(&case.notice_id), "{}", case.name);
        assert_eq!(
            notice.sign_digest().0,
            domain(&case.sign_digest),
            "{}",
            case.name
        );
    }
}
