// Deterministic Gloas light-client fixture. Keep the archived finalized payload
// and its execution proof. Two distinct test committees attest across period 0 -> 1.
import { keccak256, toRlp } from "viem";
import { pair } from "./reference.mjs";
import { readFileSync, writeFileSync } from "node:fs";
import {
  bytes,
  hex,
  zero,
  committee,
  headerRoot,
  stateProof,
  currentIndex,
  nextIndex,
  finalizedIndex,
  testSigner,
} from "./committee-fixture.mjs";
const base = new URL("../../genesis/", import.meta.url);
const evidence = JSON.parse(readFileSync(new URL("evidence.json", base)));
const authority = JSON.parse(readFileSync(new URL("authority.json", base)));

const { aggregate, domain } = testSigner(authority);
const current = committee(1n),
  next = committee(2n);
const finalized = evidence.light.data.finalized_header;
const checkpointState = stateProof([[currentIndex, current.root]]);
const checkpoint = { ...finalized.beacon, slot: "1", state_root: checkpointState.root };
const transition = stateProof([
  [nextIndex, next.root],
  [finalizedIndex, headerRoot(finalized.beacon)],
]);
const updateHeader = { ...finalized.beacon, slot: "32", state_root: transition.root };
const update = {
  version: "gloas",
  data: {
    attested_header: { beacon: updateHeader },
    finalized_header: finalized,
    signature_slot: "33",
    sync_aggregate: aggregate(updateHeader, 1n),
    finality_branch: transition.branch(finalizedIndex),
    next_sync_committee: next.data,
    next_sync_committee_branch: transition.branch(nextIndex),
  },
};
const attested = evidence.light.data.attested_header;
attested.beacon.slot = "64";
evidence.light.data.signature_slot = "65";
evidence.light.data.sync_aggregate = aggregate(attested.beacon, 2n);
evidence.bootstrap = {
  version: "gloas",
  data: {
    header: { beacon: checkpoint },
    current_sync_committee: current.data,
    current_sync_committee_branch: checkpointState.branch(currentIndex),
  },
};
evidence.updates = [update];
// Some clients return a populated genesis header while the authenticated
// finalized checkpoint is still zero. Sign the zero-leaf state independently.
const early = structuredClone(update);
const earlyState = stateProof([
  [nextIndex, next.root],
  [finalizedIndex, zero],
]);
const earlyHeader = early.data.attested_header.beacon;
earlyHeader.slot = "56";
earlyHeader.state_root = earlyState.root;
early.data.signature_slot = "57";
early.data.sync_aggregate = aggregate(earlyHeader, 1n);
early.data.finalized_header.beacon.slot = "0";
early.data.finality_branch = earlyState.branch(finalizedIndex);
early.data.next_sync_committee_branch = earlyState.branch(nextIndex);
evidence.zeroCheckpointUpdate = early;
// Lighthouse serves the canonical empty Gloas header for a zero checkpoint.
// Keep exactly the same signed state and proof as the populated negative case.
const empty = structuredClone(early);
empty.data.finalized_header = {
  beacon: {
    slot: "0",
    proposer_index: "0",
    parent_root: hex(zero),
    state_root: hex(zero),
    body_root: hex(zero),
  },
  execution_block_hash: hex(zero),
  execution_branch: Array(11).fill(hex(zero)),
};
evidence.emptyCheckpointUpdate = empty;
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

// Across skipped slots the child can still select the published parent's execution.
authority.lightClient.Checkpoint = hex(headerRoot(checkpoint));
const otherDomain = Buffer.from(domain);
otherDomain[4] ^= 1;
const parent = structuredClone(evidence.light);
parent.data.attested_header.beacon.slot = "38";
parent.data.signature_slot = "42";
parent.data.sync_aggregate = aggregate(parent.data.attested_header.beacon, 1n);
const executed = evidence.header.hash;
const executedParentIndex = 2856;
const body = stateProof([[executedParentIndex, bytes(executed)]]);
const selected = {
  beacon: {
    ...finalized.beacon,
    slot: "40",
    parent_root: hex(headerRoot(finalized.beacon)),
    body_root: body.root,
  },
  execution_block_hash: executed,
  execution_branch: body.branch(executedParentIndex),
};
const state = stateProof([[finalizedIndex, headerRoot(selected.beacon)]]);
const observed = structuredClone(selected);
observed.beacon.slot = "44";
observed.beacon.state_root = state.root;
const child = {
  version: "gloas",
  data: {
    finalized_header: selected,
    attested_header: observed,
    finality_branch: state.branch(finalizedIndex),
    signature_slot: "45",
    sync_aggregate: aggregate(observed.beacon, 1n),
  },
};
// A second signed history crosses the trusted parent's slot on a different Beacon branch.
const divergent = structuredClone(child);
divergent.data.finalized_header.beacon.parent_root = hex(headerRoot(other));
const divergentState = stateProof([
  [finalizedIndex, headerRoot(divergent.data.finalized_header.beacon)],
]);
divergent.data.attested_header.beacon.state_root = divergentState.root;
divergent.data.finality_branch = divergentState.branch(finalizedIndex);
divergent.data.sync_aggregate = aggregate(divergent.data.attested_header.beacon, 1n);
// Both children descend directly from the published parent and retain its EL hash.
const sibling = structuredClone(child);
sibling.data.finalized_header.beacon.proposer_index = String(
  BigInt(selected.beacon.proposer_index) + 1n,
);
const siblingState = stateProof([
  [finalizedIndex, headerRoot(sibling.data.finalized_header.beacon)],
]);
sibling.data.attested_header.beacon.state_root = siblingState.root;
sibling.data.finality_branch = siblingState.branch(finalizedIndex);
sibling.data.sync_aggregate = aggregate(sibling.data.attested_header.beacon, 1n);
// A later signed Beacon block selects a different Amsterdam header at the same EL height.
const conflictingHeader = { ...evidence.header, stateRoot: hex(zero) };
const quantity = (q) => (q === "0x0" ? "0x" : q.length % 2 ? "0x0" + q.slice(2) : q);
function executionRLP(el) {
  return toRlp([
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
    el.blockAccessListHash,
    quantity(el.slotNumber),
  ]);
}
conflictingHeader.hash = keccak256(executionRLP(conflictingHeader));
const executionConflict = structuredClone(child);
const conflictingBody = stateProof([[executedParentIndex, bytes(conflictingHeader.hash)]]);
const conflictingFinal = executionConflict.data.finalized_header;
conflictingFinal.execution_block_hash = conflictingHeader.hash;
conflictingFinal.execution_branch = conflictingBody.branch(executedParentIndex);
conflictingFinal.beacon.body_root = conflictingBody.root;
const conflictingState = stateProof([[finalizedIndex, headerRoot(conflictingFinal.beacon)]]);
executionConflict.data.finality_branch = conflictingState.branch(finalizedIndex);
executionConflict.data.attested_header.beacon.state_root = conflictingState.root;
executionConflict.data.sync_aggregate = aggregate(
  executionConflict.data.attested_header.beacon,
  1n,
);
const inherited = {
  authority,
  bootstrap: evidence.bootstrap,
  executionGenesis: evidence.executionGenesis,
  header: evidence.header,
  parent,
  child,
  divergent,
  sibling,
  conflictingHeader,
  executionConflict,
  conflictingAncestor: other,
  wrongDomain: aggregate(parent.data.attested_header.beacon, 1n, otherDomain),
};
writeFileSync(
  new URL("../gloas-inherit.json", import.meta.url),
  JSON.stringify(inherited, null, 2) + "\n",
);

// Offline boundary vectors only. This synthetic committee is never a trusted
// checkpoint for a network connection. The EL genesis is the real Hoodi header.
const { gloasEpoch, forkVersion, ...hoodi } = JSON.parse(
  readFileSync(new URL("../protocol/hoodi.json", base)),
);
const activation = gloasEpoch * 32;
const size = 512;
const synthetic = committee(3n, size);
const bootState = stateProof([[currentIndex, synthetic.root]]);
const bootHeader = { ...checkpoint, slot: String(activation), state_root: bootState.root };
hoodi.lightClient = { Checkpoint: hex(headerRoot(bootHeader)), ForkVersion: forkVersion };
const hoodiDomain = Buffer.concat([
  Buffer.from([7, 0, 0, 0]),
  pair(
    Buffer.concat([bytes(forkVersion), Buffer.alloc(28)]),
    bytes(hoodi.beaconGenesis.genesis_validators_root),
  ).subarray(0, 28),
]);
function boundary(slot) {
  const header = {
    ...evidence.header,
    slotNumber: "0x" + slot.toString(16),
    timestamp:
      "0x" + (Number(hoodi.beaconGenesis.genesis_time) + slot * hoodi.slotSeconds).toString(16),
  };
  const rlp = executionRLP(header);
  header.hash = keccak256(rlp);
  const proof = stateProof([[executedParentIndex, bytes(header.hash)]]);
  // Commit an earlier Beacon block in the signed state's block_roots
  // ring. Even the rejected parent has valid state and body branches.
  const target = { ...bootHeader, slot: String(activation + 1), body_root: proof.root };
  const ringIndex = 352 * 8192 + (Number(target.slot) % 8192);
  const ring = stateProof([[ringIndex, headerRoot(target)]]);
  const final = {
    beacon: { ...target, slot: String(activation + 32), state_root: ring.root },
    execution_block_hash: header.hash,
    execution_branch: proof.branch(executedParentIndex),
  };
  const state = stateProof([[finalizedIndex, headerRoot(final.beacon)]]);
  const signed = structuredClone(final);
  signed.beacon.slot = String(activation + 96);
  signed.beacon.state_root = state.root;
  return {
    header,
    opening: {
      Block: target,
      ExecutionBranch: proof.branch(executedParentIndex),
      ExecutionRLP: rlp,
      StateBranch: ring.branch(ringIndex),
    },
    light: {
      version: "gloas",
      data: {
        attested_header: signed,
        finalized_header: final,
        signature_slot: String(activation + 97),
        sync_aggregate: aggregate(signed.beacon, 3n, hoodiDomain, size),
        finality_branch: state.branch(finalizedIndex),
      },
    },
  };
}
writeFileSync(
  new URL("../hoodi-boundary.json", import.meta.url),
  JSON.stringify(
    {
      authority: hoodi,
      bootstrap: {
        version: "gloas",
        data: {
          header: { beacon: bootHeader },
          current_sync_committee: synthetic.data,
          current_sync_committee_branch: bootState.branch(currentIndex),
        },
      },
      updates: [],
      ...boundary(activation),
      before: boundary(activation - 1),
    },
    null,
    2,
  ) + "\n",
);
