import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { emit, keccak } from "./reference.mjs";

const vectors = [0, 224].map((first) => {
  const header = Buffer.from(Array.from({ length: 32 }, (_, i) => first + i));
  const id = Buffer.alloc(32);
  id.write("METIS_BLOCK_ID");
  const sign = Buffer.alloc(32);
  sign.write("METIS_BLOCK_SIGN");
  return {
    name: first === 0 ? "baseline" : "change_header_root",
    header_root: header.toString("hex"),
    block_id_domain: id.toString("hex"),
    block_signing_domain: sign.toString("hex"),
    block_id: keccak(Buffer.concat([header, id])),
    sign_digest: keccak(Buffer.concat([header, sign])),
  };
});
for (const v of vectors) {
  assert.notEqual(v.block_id, v.sign_digest);
  const root = Buffer.from(v.header_root, "hex");
  for (const [domainHex, expected] of [
    [v.block_id_domain, v.block_id],
    [v.block_signing_domain, v.sign_digest],
  ]) {
    const domain = Buffer.from(domainHex, "hex");
    const input = Buffer.concat([root, domain]);
    assert.equal(keccak(input), expected, v.name);
    for (const wrong of [
      createHash("sha256").update(input).digest("hex"),
      createHash("sha3-256").update(input).digest("hex"),
      keccak(Buffer.concat([domain, root])),
      keccak(Buffer.concat([Buffer.from(root).reverse(), domain])),
      keccak(Buffer.from(input.toString("hex"))),
      v.header_root,
    ])
      assert.notEqual(wrong, expected, v.name);
  }
}
emit(vectors);
