// Independent Metis Keystore V1 vector generator. Run from any directory.
import assert from "node:assert/strict";
import { argon2Sync, createECDH, createHash, createPrivateKey, createPublicKey } from "node:crypto";
import { readFileSync, writeFileSync } from "node:fs";
import { xchacha20poly1305 } from "@noble/ciphers/chacha.js";

const params = { memory: 65536, iterations: 3, parallelism: 4 };
const definitions = [
  { name: "secp256k1", id: 1, publicSize: 33 },
  { name: "ml-dsa-44", id: 2, publicSize: 1312, oidTail: 17 },
  { name: "ml-dsa-65", id: 3, publicSize: 1952, oidTail: 18 },
  { name: "ml-dsa-87", id: 4, publicSize: 2592, oidTail: 19 },
];

const hex = (bytes) => Buffer.from(bytes).toString("hex");
const integer = (value, size) => {
  const out = Buffer.alloc(size);
  out.writeUIntBE(value, 0, size);
  return out;
};
function publicKey(algorithm, secret) {
  if (algorithm.name === "secp256k1") {
    const key = createECDH("secp256k1");
    key.setPrivateKey(secret);
    return key.getPublicKey(undefined, "compressed");
  }
  // RFC 9881 seed-only PKCS#8. OpenSSL independently performs FIPS 204 KeyGen.
  const oid = Buffer.from([6, 9, 0x60, 0x86, 0x48, 1, 0x65, 3, 4, 3, algorithm.oidTail]);
  const pkcs8 = Buffer.concat([
    Buffer.from([0x30, 0x34, 2, 1, 0, 0x30, oid.length]),
    oid,
    Buffer.from([4, 0x22, 0x80, 0x20]),
    secret,
  ]);
  const key = createPrivateKey({ key: pkcs8, format: "der", type: "pkcs8" });
  const spki = createPublicKey(key).export({ format: "der", type: "spki" });
  const header = Buffer.concat([
    Buffer.from([0x30, 0x82]),
    integer(spki.length - 4, 2),
    Buffer.from([0x30, oid.length]),
    oid,
    Buffer.from([3, 0x82]),
    integer(algorithm.publicSize + 1, 2),
    Buffer.from([0]),
  ]);
  assert.deepEqual(spki.subarray(0, header.length), header);
  return spki.subarray(header.length);
}

const vectors = definitions.map((algorithm) => {
  const secret = Buffer.alloc(32, algorithm.id + 32);
  const password = Buffer.concat([
    Buffer.from("Metis test é ", "utf8"),
    Buffer.from([0, 255, algorithm.id]),
  ]);
  const salt = Buffer.alloc(32, algorithm.id + 48);
  const nonce = Buffer.alloc(24, algorithm.id + 64);
  const pub = publicKey(algorithm, secret);
  assert.equal(pub.length, algorithm.publicSize);
  const keyid = createHash("sha3-256")
    .update("keystore/keyid/v1")
    .update(integer(algorithm.id, 2))
    .update(pub)
    .digest();
  const aad = Buffer.concat([
    Buffer.from("keystore"),
    integer(1, 4),
    integer(algorithm.id, 2),
    keyid,
    integer(params.memory, 4),
    integer(params.iterations, 4),
    integer(params.parallelism, 1),
    salt,
  ]);
  assert.equal(aad.length, 87);
  const derivedKey = argon2Sync("argon2id", {
    message: password,
    nonce: salt,
    memory: params.memory,
    passes: params.iterations,
    parallelism: params.parallelism,
    tagLength: 32,
  });
  const ciphertext = Buffer.concat([
    nonce,
    xchacha20poly1305(derivedKey, nonce, aad).encrypt(secret),
  ]);
  assert.equal(ciphertext.length, 72);
  return {
    algorithm: algorithm.name,
    secret: hex(secret),
    publicKey: hex(pub),
    keyID: hex(keyid),
    password: hex(password),
    salt: hex(salt),
    nonce: hex(nonce),
    kdf: params,
    derivedKey: hex(derivedKey),
    aad: hex(aad),
    ciphertext: hex(ciphertext),
    keystore: {
      version: 1,
      algorithm: algorithm.name,
      keyid: hex(keyid),
      kdf: { ...params, salt: hex(salt) },
      ciphertext: hex(ciphertext),
    },
  };
});

const output = new URL("../keystore-v1.json", import.meta.url);
const payload = JSON.stringify(vectors, null, 2) + "\n";
if (process.argv.includes("--write")) writeFileSync(output, payload);
else assert.equal(readFileSync(output, "utf8"), payload, "Keystore V1 vectors diverged");
