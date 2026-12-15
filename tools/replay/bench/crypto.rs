use alloy_consensus::{TxEnvelope, transaction::SignerRecoverable};
use alloy_eips::eip2718::Decodable2718;
use alloy_primitives::{Bytes, hex, keccak256};
use evm2::precompiles::crypto;
use std::{hint::black_box, time::Instant};

fn measure<T: AsRef<[u8]>>(label: &str, n: u32, mut f: impl FnMut() -> T) {
    let digest = keccak256(f());
    let mut samples = [0; 7];
    for s in &mut samples {
        let start = Instant::now();
        for _ in 0..n {
            black_box(f());
        }
        *s = start.elapsed().as_nanos() / u128::from(n);
    }
    samples.sort();
    println!("MICRO {label} {} {digest}", samples[3]);
}

#[test]
fn backends() {
    let wallet: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/wallet-interval/interval.json"
    ))
    .unwrap();
    let raw: Bytes = serde_json::from_value(wallet["Transactions"][0].clone()).unwrap();
    let tx = TxEnvelope::decode_2718_exact(&raw).unwrap();
    let sig = tx.signature().as_rsy();
    let msg = tx.signature_hash();
    let recover = || {
        crypto()
            .secp256k1_ecrecover(black_box(sig.first_chunk().unwrap()), sig[64], msg.as_ref())
            .unwrap()
    };
    assert_eq!(&recover()[12..], tx.recover_signer().unwrap().as_slice());
    measure("sender", 300, || black_box(&tx).recover_signer().unwrap());
    measure("ecrecover", 300, recover);
    measure("keccak4096", 2000, || keccak256(black_box(&[42u8; 4096])));
    measure("mapG1", 200, || {
        crypto().bls12_381_fp_to_g1(black_box(&[1; 48])).unwrap()
    });
    let mut g = [0; 64];
    g[31] = 1;
    g[63] = 2;
    measure("bn254", 100, || {
        crypto().bn254_g1_mul(black_box(&g), &[42; 32]).unwrap()
    });
    measure("modexp", 100, || {
        crypto()
            .modexp(black_box(&[3; 256]), &[1, 0, 1], &[253; 256])
            .unwrap()
    });
    let da: serde_json::Value = serde_json::from_str(include_str!(
        "../../../spec/testvectors/da/current-range.json"
    ))
    .unwrap();
    let data: Bytes = serde_json::from_value(da["pointEvaluationInput"].clone()).unwrap();
    measure("kzg", 8, || {
        let v = black_box(&data);
        crypto()
            .verify_kzg_proof(
                v[32..64].try_into().unwrap(),
                v[64..96].try_into().unwrap(),
                v[96..144].try_into().unwrap(),
                v[144..].try_into().unwrap(),
            )
            .unwrap();
        [1u8]
    });
    // evm2 1.0.0 secp256r1 ok_1 vector.
    let v = hex!(
        "b5a77e7a90aa14e0bf5f337f06f597148676424fae26e175c6e5621c34351955289f319789da424845c9eac935245fcddd805950e2f02506d09be7e411199556d262144475b1fa46ad85250728c600c53dfd10f8b3f4adf140e27241aec3c2da3a81046703fccf468b48b145f939efdbb96c3786db712b3113bb2488ef286cdcef8afe82d200a5bb36b5462166e8ce77f2d831a52ef2135b2af188110beaefb1"
    );
    measure("p256", 100, || {
        let v = black_box(&v);
        assert!(crypto().secp256r1_verify_signature(
            v[..32].try_into().unwrap(),
            v[32..96].try_into().unwrap(),
            v[96..].try_into().unwrap()
        ));
        [1u8]
    });
}
