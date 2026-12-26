// Synthetic Gloas committees for deterministic offline tests only.
import { pair, uintLE } from "./reference.mjs";
import { createRequire } from "node:module";
const require = createRequire(import.meta.url);
const { bls12_381: bls } = createRequire(require.resolve("viem"))("@noble/curves/bls12-381");

const bytes = (hex) => Buffer.from(hex.slice(2), "hex");
const hex = (value) => "0x" + Buffer.from(value).toString("hex");
const zero = Buffer.alloc(32);
const word = (n) => uintLE(n, 32);
function root(chunks) {
  while (chunks.length > 1) {
    const parents = [];
    for (let i = 0; i < chunks.length; i += 2) parents.push(pair(chunks[i], chunks[i + 1]));
    chunks = parents;
  }
  return chunks[0];
}
function headerRoot(h) {
  return root([
    word(h.slot),
    word(h.proposer_index),
    bytes(h.parent_root),
    bytes(h.state_root),
    bytes(h.body_root),
    zero,
    zero,
    zero,
  ]);
}
// Only the leaves opened by the state proofs need nonzero sibling digests.
function stateProof(entries) {
  const nodes = new Map(entries);
  for (let i = Math.max(...nodes.keys()); i > 1; --i) {
    if (nodes.has(i)) nodes.set(i >> 1, pair(nodes.get(i & ~1) ?? zero, nodes.get(i | 1) ?? zero));
  }
  return {
    root: hex(nodes.get(1)),
    branch(index) {
      const path = [];
      while (index > 1) {
        path.push(hex(nodes.get(index ^ 1) ?? zero));
        index >>= 1;
      }
      return path;
    },
  };
}

const minimalSize = 32;
function committee(key, committeeSize = minimalSize) {
  // A single deterministic key occupies every seat of each test committee.
  const pub = bls.getPublicKey(key);
  const aggregate = bls.getPublicKey(key * BigInt(committeeSize));
  const pubRoot = (k) => pair(k, Buffer.alloc(16));
  return {
    root: pair(root(Array(committeeSize).fill(pubRoot(pub))), pubRoot(aggregate)),
    data: { pubkeys: Array(committeeSize).fill(hex(pub)), aggregate_pubkey: hex(aggregate) },
  };
}

// Gloas BeaconState generalized indices.
const currentIndex = 2945,
  nextIndex = 2946,
  finalizedIndex = 735;

export {
  bytes,
  hex,
  zero,
  committee,
  headerRoot,
  stateProof,
  currentIndex,
  nextIndex,
  finalizedIndex,
};

export function testSigner(authority) {
  const forkRoot = pair(
    Buffer.concat([bytes(authority.lightClient.ForkVersion), Buffer.alloc(28)]),
    bytes(authority.beaconGenesis.genesis_validators_root),
  );
  const domain = Buffer.concat([Buffer.from([7, 0, 0, 0]), forkRoot.subarray(0, 28)]);
  function aggregate(header, key, signingDomain = domain, committeeSize = minimalSize) {
    const signature = bls.sign(
      pair(headerRoot(header), signingDomain),
      key * BigInt(committeeSize),
      {
        DST: "BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_",
      },
    );
    return {
      sync_committee_bits: hex(Buffer.alloc(committeeSize / 8, 255)),
      sync_committee_signature: hex(signature),
    };
  }
  return { aggregate, domain };
}
