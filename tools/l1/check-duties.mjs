// Check actual finalized proposals and rewarded votes against the genesis registry.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { setTimeout as sleep } from "node:timers/promises";

const work = process.argv[2];
const read = (name) => JSON.parse(readFileSync(work + "/" + name + ".json"));
const { bn0, bn1 } = read("sources");
const groups = read("validator-keys");
const owners = new Map();
for (const [name, keys] of Object.entries(groups)) {
  for (const key of keys) {
    assert(!owners.has(key), "duplicate signing key");
    owners.set(key, name);
  }
}

async function beacon(url, path, options) {
  const res = await fetch(url + "/eth/v1/beacon/" + path, options);
  assert.ok(res.ok, path + " " + res.status);
  return res.json();
}
const { data: registry } = await beacon(bn0, "states/genesis/validators");
const byIndex = new Map(
  registry.map(({ index, validator }) => [index, owners.get(validator.pubkey)]),
);
assert.equal(byIndex.size, owners.size);
assert.deepEqual(new Set(registry.map((v) => v.validator.pubkey)), new Set(owners.keys()));

const nodes = [bn0, bn1];
const { data: spec } = await (await fetch(bn0 + "/eth/v1/config/spec")).json();
const slots = Number(spec.SLOTS_PER_EPOCH);
const slotMillis = Number(spec.SECONDS_PER_SLOT) * 1000;
assert(slots > 0 && slotMillis > 0, "invalid Beacon timing");
const deadline = Date.now() + 4 * slots * slotMillis;
let sampled = 0;
let missing = "no finalized post-genesis reward epoch";
for (;;) {
  const tips = await Promise.all(nodes.map((bn) => beacon(bn, "headers/finalized")));
  const tip = tips
    .map((r) => r.data)
    .sort((a, b) => Number(a.header.message.slot) - Number(b.header.message.slot))[0];
  for (const bn of nodes) {
    const final = await beacon(bn, "headers/" + tip.root);
    assert(final.finalized && final.execution_optimistic === false && final.data.canonical);
    assert.equal(final.data.root, tip.root);
  }
  const end = Number(tip.header.message.slot);
  // Genesis is not a proposal. Epoch zero can be empty while clients
  // initialize, and a short sample can omit a group's assigned proposals.
  const epoch = Math.floor(end / slots) - 2;
  if (epoch > sampled) {
    sampled = epoch;
    const results = await duties(tip, epoch, end);
    const absent = results.filter((r) => !r.proposed || !r.voted);
    if (!absent.length) {
      for (const result of results) console.log(result);
      break;
    }
    missing = "missing finalized proposals or attestations: " + JSON.stringify(absent);
  }
  if (Date.now() >= deadline) throw Error(missing);
  await sleep(slotMillis);
}

async function duties(tip, epoch, end) {
  const { data: rewards } = await beacon(bn0, "rewards/attestations/" + epoch, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: "[]",
  });
  const votes = rewards.total_rewards
    .filter((v) => BigInt(v.source) > 0n && BigInt(v.target) > 0n)
    .map((v) => byIndex.get(v.validator_index));
  const proposals = [];
  for (let slot = epoch * slots; slot <= end; slot++) {
    const res = await fetch(bn0 + "/eth/v1/beacon/headers/" + slot);
    if (res.status === 404) continue;
    assert(res.ok);
    const block = await res.json();
    assert(block.finalized && block.data.canonical && block.execution_optimistic === false);
    proposals.push(byIndex.get(block.data.header.message.proposer_index));
  }
  return ["prysm", "lighthouse"].map((name) => ({
    name,
    validators: groups[name].length,
    epoch,
    voted: votes.filter((v) => v === name).length,
    proposed: proposals.filter((v) => v === name).length,
    end,
    root: tip.root,
  }));
}
