// Deterministic Fulu light-client fixture. Keep the archived finalized payload
// and its execution proof. Two distinct test committees attest across period 0 -> 1.
import { keccak256, toRlp } from "viem";
import { pair, uintLE } from "./reference.mjs";
import { createRequire } from "node:module";
import { readFileSync, writeFileSync } from "node:fs";
const require = createRequire(import.meta.url);
const { bls12_381: bls } = createRequire(require.resolve("viem"))("@noble/curves/bls12-381");
const base = new URL("../../genesis/", import.meta.url);
const evidence = JSON.parse(readFileSync(new URL("evidence.json", base)));
const authority = JSON.parse(readFileSync(new URL("authority.json", base)));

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

const committeeSize = 512;
function committee(key) {
  // A single deterministic key occupies every seat of each test committee.
  const pub = bls.getPublicKey(key);
  const aggregate = bls.getPublicKey(key * BigInt(committeeSize));
  const pubRoot = (k) => pair(k, Buffer.alloc(16));
  return {
    root: pair(root(Array(committeeSize).fill(pubRoot(pub))), pubRoot(aggregate)),
    data: { pubkeys: Array(committeeSize).fill(hex(pub)), aggregate_pubkey: hex(aggregate) },
  };
}

const forkRoot = pair(
  Buffer.concat([bytes(authority.lightClient.ForkVersion), Buffer.alloc(28)]),
  bytes(authority.beaconGenesis.genesis_validators_root),
);
const domain = Buffer.concat([Buffer.from([7, 0, 0, 0]), forkRoot.subarray(0, 28)]);
function aggregate(header, key, signingDomain = domain) {
  const signature = bls.sign(pair(headerRoot(header), signingDomain), key * BigInt(committeeSize), {
    DST: "BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_",
  });
  return {
    sync_committee_bits: hex(Buffer.alloc(committeeSize / 8, 255)),
    sync_committee_signature: hex(signature),
  };
}

// Fulu BeaconState generalized indices.
const currentIndex = 86,
  nextIndex = 87,
  finalizedIndex = 169;
const current = committee(1n),
  next = committee(2n);
const finalized = evidence.light.data.finalized_header;
const checkpointState = stateProof([[currentIndex, current.root]]);
const checkpoint = { ...finalized.beacon, slot: "1", state_root: checkpointState.root };
const transition = stateProof([
  [nextIndex, next.root],
  [finalizedIndex, headerRoot(finalized.beacon)],
]);
const updateHeader = { ...finalized.beacon, slot: "128", state_root: transition.root };
const update = {
  version: "fulu",
  data: {
    attested_header: { beacon: updateHeader },
    finalized_header: finalized,
    signature_slot: "129",
    sync_aggregate: aggregate(updateHeader, 1n),
    finality_branch: transition.branch(finalizedIndex),
    next_sync_committee: next.data,
    next_sync_committee_branch: transition.branch(nextIndex),
  },
};
const attested = evidence.light.data.attested_header;
attested.beacon.slot = "8192";
evidence.light.data.signature_slot = "8193";
evidence.light.data.sync_aggregate = aggregate(attested.beacon, 2n);
evidence.bootstrap = {
  version: "fulu",
  data: {
    header: { beacon: checkpoint },
    current_sync_committee: current.data,
    current_sync_committee_branch: checkpointState.branch(currentIndex),
  },
};
evidence.updates = [update];
// Valid signatures over the same messages, made by the other period's committee.
evidence.priorCommitteeFinality = aggregate(attested.beacon, 1n);
evidence.nextCommitteeTransition = aggregate(updateHeader, 2n);
// A second genuinely attested finality at the same slot, under the same
// bootstrap. Change only Beacon consensus fields; keep the executed payload valid.
const conflict = structuredClone(evidence.light);
const other = conflict.data.finalized_header.beacon;
other.proposer_index = String(BigInt(other.proposer_index) + 1n);
const otherState = stateProof([[finalizedIndex, headerRoot(other)]]);
conflict.data.finality_branch = otherState.branch(finalizedIndex);
conflict.data.attested_header.beacon.state_root = otherState.root;
conflict.data.sync_aggregate = aggregate(conflict.data.attested_header.beacon, 2n);
evidence.conflictingFinality = conflict;
writeFileSync(
  new URL("../committee-transition.json", import.meta.url),
  JSON.stringify(evidence, null, 2) + "\n",
);
console.log(hex(headerRoot(checkpoint)));

// Across skipped slots the signing domain follows signature_slot - 1. A later
// Gloas finalized body can still select the execution hash of the Fulu parent.
const activation = 160;
const gloasVersion = "0x070b81ed";
const forkAuthority = structuredClone(authority);
forkAuthority.gloasEpoch = String(activation / 32);
forkAuthority.lightClient.GloasVersion = gloasVersion;
forkAuthority.lightClient.Checkpoint = hex(headerRoot(checkpoint));
forkAuthority.chain.amsterdamTime =
  Number(authority.beaconGenesis.genesis_time) + activation * authority.slotSeconds;
const gloasRoot = pair(
  Buffer.concat([bytes(gloasVersion), Buffer.alloc(28)]),
  bytes(authority.beaconGenesis.genesis_validators_root),
);
const gloasDomain = Buffer.concat([domain.subarray(0, 4), gloasRoot.subarray(0, 28)]);
const parent = structuredClone(evidence.light);
parent.data.attested_header.beacon.slot = "158";
parent.data.signature_slot = "162";
parent.data.sync_aggregate = aggregate(parent.data.attested_header.beacon, 1n, gloasDomain);
const executed = evidence.header.hash;
const body = stateProof([[2856, bytes(executed)]]);
const selected = {
  beacon: {
    ...finalized.beacon,
    slot: String(activation),
    parent_root: hex(headerRoot(finalized.beacon)),
    body_root: body.root,
  },
  execution_block_hash: executed,
  execution_branch: body.branch(2856),
};
const state = stateProof([[735, headerRoot(selected.beacon)]]);
const observed = structuredClone(selected);
observed.beacon.slot = "164";
observed.beacon.state_root = state.root;
const child = {
  version: "gloas",
  data: {
    finalized_header: selected,
    attested_header: observed,
    finality_branch: state.branch(735),
    signature_slot: "165",
    sync_aggregate: aggregate(observed.beacon, 1n, gloasDomain),
  },
};
// Gloas wire format carrying two Fulu headers. Pad the Deneb block-hash
// branch to Gloas depth and bind the signature to the untouched SSZ Beacon header.
const upgraded = structuredClone(parent);
upgraded.version = "gloas";
for (const which of ["attested_header", "finalized_header"]) {
  const h = upgraded.data[which];
  const p = h.execution;
  const bloom = bytes(p.logs_bloom);
  const extra = bytes(p.extra_data);
  // Open field 12 (block_hash) inside the original Deneb payload header.
  const payloadBranch = [
    bytes(p.transactions_root),
    pair(bytes(p.withdrawals_root), word(p.blob_gas_used)),
    root([
      word(p.gas_used),
      word(p.timestamp),
      pair(Buffer.concat([extra, Buffer.alloc(32 - extra.length)]), word(extra.length)),
      word(p.base_fee_per_gas),
    ]),
    root([
      bytes(p.parent_hash),
      Buffer.concat([bytes(p.fee_recipient), Buffer.alloc(12)]),
      bytes(p.state_root),
      bytes(p.receipts_root),
      root(Array.from({ length: 8 }, (_, i) => bloom.subarray(32 * i, 32 * (i + 1)))),
      bytes(p.prev_randao),
      word(p.block_number),
      word(p.gas_limit),
    ]),
    root([word(p.excess_blob_gas), ...Array(15).fill(zero)]),
  ];
  delete h.execution;
  h.execution_block_hash = p.block_hash;
  h.execution_branch = [hex(zero), hex(zero), ...payloadBranch.map(hex), ...h.execution_branch];
}
upgraded.data.finality_branch = [hex(zero), hex(zero), ...upgraded.data.finality_branch];
// A second signed history crosses the trusted parent's slot on a different Beacon branch.
const divergent = structuredClone(child);
divergent.data.finalized_header.beacon.parent_root = hex(headerRoot(other));
const divergentState = stateProof([[735, headerRoot(divergent.data.finalized_header.beacon)]]);
divergent.data.attested_header.beacon.state_root = divergentState.root;
divergent.data.finality_branch = divergentState.branch(735);
divergent.data.sync_aggregate = aggregate(divergent.data.attested_header.beacon, 1n, gloasDomain);
// Both children descend directly from the published parent and retain its EL hash.
const sibling = structuredClone(child);
sibling.data.finalized_header.beacon.proposer_index = String(
  BigInt(selected.beacon.proposer_index) + 1n,
);
const siblingState = stateProof([[735, headerRoot(sibling.data.finalized_header.beacon)]]);
sibling.data.attested_header.beacon.state_root = siblingState.root;
sibling.data.finality_branch = siblingState.branch(735);
sibling.data.sync_aggregate = aggregate(sibling.data.attested_header.beacon, 1n, gloasDomain);
// A later signed Beacon block selects a different Osaka header at the same EL height.
const conflictingHeader = { ...evidence.header, stateRoot: hex(zero) };
const el = conflictingHeader;
const quantity = (q) => (q === "0x0" ? "0x" : q.length % 2 ? "0x0" + q.slice(2) : q);
el.hash = keccak256(
  toRlp([
    el.parentHash,
    el.sha3Uncles,
    el.miner,
    el.stateRoot,
    el.transactionsRoot,
    el.receiptsRoot,
    el.logsBloom,
    ...[el.difficulty, el.number, el.gasLimit, el.gasUsed, el.timestamp].map(quantity),
    el.extraData,
    el.mixHash,
    el.nonce,
    quantity(el.baseFeePerGas),
    el.withdrawalsRoot,
    quantity(el.blobGasUsed),
    quantity(el.excessBlobGas),
    el.parentBeaconBlockRoot,
    el.requestsHash,
  ]),
);
const executionConflict = structuredClone(child);
const conflictingBody = stateProof([[2856, bytes(el.hash)]]);
const conflictingFinal = executionConflict.data.finalized_header;
conflictingFinal.execution_block_hash = el.hash;
conflictingFinal.execution_branch = conflictingBody.branch(2856);
conflictingFinal.beacon.body_root = conflictingBody.root;
const conflictingState = stateProof([[735, headerRoot(conflictingFinal.beacon)]]);
executionConflict.data.finality_branch = conflictingState.branch(735);
executionConflict.data.attested_header.beacon.state_root = conflictingState.root;
executionConflict.data.sync_aggregate = aggregate(
  executionConflict.data.attested_header.beacon,
  1n,
  gloasDomain,
);
const inherited = {
  authority: forkAuthority,
  bootstrap: evidence.bootstrap,
  executionGenesis: evidence.executionGenesis,
  header: evidence.header,
  parent,
  child,
  upgraded,
  divergent,
  sibling,
  conflictingHeader,
  executionConflict,
  conflictingAncestor: other,
  wrongDomain: aggregate(parent.data.attested_header.beacon, 1n),
};
writeFileSync(
  new URL("../gloas-inherit.json", import.meta.url),
  JSON.stringify(inherited, null, 2) + "\n",
);
