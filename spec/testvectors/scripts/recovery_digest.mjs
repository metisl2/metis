import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { encodeNotice } from "./recovery_notice.mjs";
import { emit, keccak, readVector, uintLE } from "./reference.mjs";

const base = readVector("recovery_notice.json").valid[0].fields;
const sequences = readVector("signed_recovery_notice.json").valid;
const idDomain = Buffer.alloc(32);
idDomain.write("METIS_RECOVERY_NOTICE_ID");
const signingDomain = Buffer.alloc(32);
signingDomain.write("METIS_RECOVERY_NOTICE_SIGN");
function vector(name, fields, signature) {
  const { root, ssz } = encodeNotice(fields);
  function digest(domain) {
    const rootBytes = Buffer.from(root, "hex");
    const input = Buffer.concat([rootBytes, domain]);
    const hash = keccak(input);
    assert.notEqual(hash, keccak(Buffer.concat([domain, rootBytes])));
    assert.notEqual(hash, createHash("sha3-256").update(input).digest("hex"));
    return hash;
  }
  const offset = uintLE(ssz.length / 2 + 4, 4).toString("hex");
  return {
    name,
    signed_ssz: ssz + offset + signature,
    notice_id: digest(idDomain),
    sign_digest: digest(signingDomain),
  };
}

const signature = sequences.find((v) => v.name === "one_chunk").signature;
const selection = [...base.SelectionId];
selection[0] ^= 1;
const cases = [
  vector("baseline", base, signature),
  vector("selection", { ...base, SelectionId: selection }, signature),
  vector("round", { ...base, RecoveryRound: 2 }, signature),
  vector("signature", base, signature + "00"),
];
for (const key of ["notice_id", "sign_digest"]) {
  assert.notEqual(cases[0][key], cases[1][key]);
  assert.notEqual(cases[0][key], cases[2][key]);
  assert.equal(cases[0][key], cases[3][key]);
}
assert.notEqual(cases[0].notice_id, cases[0].sign_digest);
emit({ id_domain: idDomain.toString("hex"), signing_domain: signingDomain.toString("hex"), cases });
