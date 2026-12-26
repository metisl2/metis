// Re-attest an isolated minimal-network fixture with a synthetic committee.
// Retain the original execution blocks, finalized headers and L2 commitments.
// Nothing is submitted to an L1 client or written to the supplied archive.
import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { emit } from "./reference.mjs";
import {
  committee,
  currentIndex,
  finalizedIndex,
  headerRoot,
  hex,
  nextIndex,
  stateProof,
  testSigner,
  zero,
} from "./committee-fixture.mjs";

const read = (name) =>
  JSON.parse(readFileSync(join(process.argv[2], name), "utf8"), (_, value, ctx) =>
    typeof value === "number" && !Number.isSafeInteger(value) ? BigInt(ctx.source) : value,
  );
const authority = read("source/authority.json");
const genesis = read("source/evidence.json");
const { aggregate } = testSigner(authority);
const key = 1n;
const test = committee(key);
const state = stateProof([[currentIndex, test.root]]);
const checkpoint = {
  ...genesis.light.data.finalized_header.beacon,
  slot: "1",
  state_root: state.root,
};
authority.lightClient.Checkpoint = hex(headerRoot(checkpoint));
function attest(evidence) {
  evidence.bootstrap = {
    version: "gloas",
    data: {
      header: { beacon: checkpoint },
      current_sync_committee: test.data,
      current_sync_committee_branch: state.branch(currentIndex),
    },
  };
  for (const { data } of evidence.updates ?? []) {
    const finalized = data.finalized_header.beacon;
    const leaf = finalized.slot === "0" ? zero : headerRoot(finalized);
    const proof = stateProof([
      [nextIndex, test.root],
      [finalizedIndex, leaf],
    ]);
    data.next_sync_committee = test.data;
    data.next_sync_committee_branch = proof.branch(nextIndex);
    data.finality_branch = proof.branch(finalizedIndex);
    data.attested_header.beacon.state_root = proof.root;
    data.sync_aggregate = aggregate(data.attested_header.beacon, key);
  }
  const d = evidence.light.data;
  d.sync_aggregate = aggregate(d.attested_header.beacon, key);
  return evidence;
}
const result = {
  "source/authority.json": authority,
  "source/evidence.json": attest(genesis),
};
const registry = readdirSync(join(process.argv[2], "accepted-finality"))
  .filter((name) => name.endsWith(".registry.json"))
  .map((name) => "accepted-finality/" + name);
for (const name of ["publication-evidence-next/publications.json", ...registry]) {
  const input = read(name);
  attest(input.Finality);
  result[name] = input;
}
for (let h = 0; h <= 4; h++) {
  const name = `history/${h}.history.json`;
  const history = h === 0 ? { Evidence: genesis } : read(name);
  if (h !== 0) attest(history.Evidence);
  result[name] = history;
  if (h > 2) continue;
  // Independently attest a second Beacon block at the same slot. Its
  // execution payload and the path back to the parent remain valid.
  const other = structuredClone(history);
  const d = other.Evidence.light.data;
  const header = d.finalized_header.beacon;
  header.proposer_index = String(BigInt(header.proposer_index) + 1n);
  const fork = stateProof([[finalizedIndex, headerRoot(header)]]);
  d.attested_header.beacon.state_root = fork.root;
  d.finality_branch = fork.branch(finalizedIndex);
  d.sync_aggregate = aggregate(d.attested_header.beacon, key);
  result[`history/${h}.conflict.json`] = other;
}
emit(result);
