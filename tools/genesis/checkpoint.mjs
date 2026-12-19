import assert from "node:assert/strict";
import { encodeAbiParameters, keccak256, parseAbiParameters, stringToHex } from "viem";
import { beaconPreset } from "../l1/preset.mjs";

const domain = keccak256(stringToHex("METIS_HISTORY_CHECKPOINT_V1"));
const words = parseAbiParameters("bytes32,bytes32,bytes32,uint64,uint64,bytes32,bytes32,uint32");

// Eight static ABI words, with big-endian integers padded on the left. The
// final word has 28 zero bytes and a uint32 at [252,256). Fork and preset
// parameters belong to the independently approved rules, never to this ID.
export function historyCheckpointID(r) {
  return keccak256(
    encodeAbiParameters(words, [
      domain,
      r.Network,
      r.Instance,
      BigInt(r.Epoch),
      BigInt(r.Slot),
      r.BlockRoot,
      r.StateRoot,
      r.HistoryVersion,
    ]),
  );
}

// Development tools use the same local authority as the native node. Retain
// prior entries when adding a reviewed version. A Registry implementation or
// a witness cannot select new rules for an already registered checkpoint.
export function historyRules(authority, network, version) {
  assert.equal(network, authority.genesis, "checkpoint Ethereum genesis");
  const approved = new Map([[1, authority]]);
  const rules = approved.get(version);
  assert.ok(rules, "unapproved History version");
  return {
    genesis: network,
    version,
    preset: rules.preset ?? "mainnet",
    gloasEpoch: BigInt(rules.gloasEpoch),
    slotsPerEpoch: beaconPreset(rules.preset).slotsPerEpoch,
  };
}

export function checkHistoryCheckpoint({ id, registration: r }, route, auth) {
  assert.equal(r.Network, route.genesisHash, "checkpoint route network");
  assert.equal(r.Instance, route.historyInstance, "checkpoint Registry instance");
  assert.equal(historyCheckpointID(r), id, "checkpoint preimage");
  return historyRules(auth, r.Network, r.HistoryVersion);
}

export function checkpointRuleFlags(rules) {
  return [
    "--ethereum-genesis-hash",
    rules.genesis,
    "--history-version",
    String(rules.version),
    "--preset",
    rules.preset,
    "--gloas-epoch",
    String(rules.gloasEpoch),
  ];
}
