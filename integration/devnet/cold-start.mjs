// Start without a Sequencer. The first registered key must win an actual
// auction before the height after its activation can be installed.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, renameSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createPublicClient, custom, encodeFunctionData, parseAbi, toHex } from "viem";
import { privateKeyToAccount } from "viem/accounts";
import { preflightKeyRequest, queuedRequests } from "../../sdk/native.ts";
import { prepareSequencerCreation, prepareValidatorAppointment } from "../../sdk/key-reveal.ts";
import { api, exportHistory, start, stop, waitFor } from "../../tools/devnet/network.mjs";

const json = (file) => JSON.parse(readFileSync(file));
const { L2RequestHub: hub } = json("spec/protocol/v1.json").SystemAddresses;
const owner = privateKeyToAccount(toHex(3, { size: 32 }));
const admin = privateKeyToAccount(toHex(4, { size: 32 }));
const isPublic = process.argv.includes("--public");
const handover = process.argv.includes("--handover");
const indexChange = process.argv.includes("--index-change");
const ingress = isPublic ? "archive" : "relay-a";
const hosts = isPublic ? ["relay-a", "relay-b", "archive", "validator"] : ["relay-a", "validator"];
mkdirSync("build", { recursive: true });
const root = mkdtempSync("build/cold-start-");
console.log(root);
const source = join(root, "source");
mkdirSync(source);
execFileSync("tar", [
  "-xzf",
  "spec/testvectors/source-history.tar.gz",
  "-C",
  source,
  "1.history.json",
  "2.history.json",
  "authority.json",
  "evidence.json",
]);
const manifest = json("spec/genesis/manifest.json");
for (const m of manifest.Sequencers) manifest.LiquidGwei += m.BondGwei + m.BidBalanceGwei;
manifest.Sequencers = [];
writeFileSync(join(source, "manifest.json"), JSON.stringify(manifest));
writeFileSync(
  join(source, "commitments.json"),
  execFileSync("build/metis-node", ["genesis", "generate", "--network", source]),
);
execFileSync("build/metis-devnet", [
  "init",
  "--dir",
  root,
  "--base-port",
  isPublic ? "26200" : "26100",
  ...(isPublic ? ["--public"] : ["--gateways", "1"]),
]);
const candidate = handover ? "validator-next" : "sequencer-a";
const member = join(root, candidate);
if (handover) {
  // Provision an independent identity, ports, database and signing journal.
  renameSync(join(root, "sequencer-b"), member);
  const path = join(member, "network.json");
  const network = json(path);
  network.Role = "validator";
  delete network.Index;
  network.RPC.HTTP = false;
  network.RPC.WS = false;
  network.RPC.IPCDisable = true;
  writeFileSync(path, JSON.stringify(network));
}
function keyMaterial(dir, sequence) {
  const cfg = json(join(dir, "operator.json"));
  const native = (action, ...args) =>
    execFileSync(
      "go",
      [
        "run",
        "./cmd/metis-key",
        "native",
        action,
        "--key-file",
        join(dir, cfg.KeyFile),
        "--password-file",
        join(dir, cfg.PasswordFile),
        "--instance",
        manifest.Instance,
        ...args,
      ],
      { encoding: "utf8" },
    ).trim();
  return {
    keyID: JSON.parse(native("public")).KeyID,
    sidecar: native("reveal", "--hub", hub, "--sequence", String(sequence)),
    publicKey: cfg.PublicKey,
  };
}
const { keyID, sidecar, publicKey } = keyMaterial(member, indexChange ? 2 : 1);
const concurrent = indexChange ? keyMaterial(join(root, "sequencer-b"), 1) : null;
const rpc = async (method, ...params) => {
  const response = await api(root, ingress, "/", { jsonrpc: "2.0", id: 1, method, params });
  if (response.error) throw Error(method + " " + response.error.message);
  return response.result;
};
const observations = { ingress, receipts: [] };
const queueAt = (height) => rpc("metis_getRequestQueue", toHex(height));
const usageAt = (id, height) => rpc("metis_getKeyUsage", id, toHex(height));
const send = async (signer, tx) => {
  const nonce = Number(await rpc("eth_getTransactionCount", signer.address, "pending"));
  const signed = await signer.signTransaction({
    chainId: manifest.ChainID,
    type: "eip1559",
    gas: 8000000n,
    maxFeePerGas: 3000000000n,
    maxPriorityFeePerGas: 6n,
    nonce,
    ...tx,
  });
  const hash = await rpc("eth_sendRawTransaction", signed);
  const receipt = await waitFor(
    () => rpc("eth_getTransactionReceipt", hash),
    "Validator inclusion of " + hash,
  );
  assert.equal(receipt.status, "0x1", JSON.stringify(receipt));
  observations.receipts.push(receipt);
  return queuedRequests(hub, receipt.logs);
};
const validator = json(join(root, "validator", "network.json"));
const head = (name) => api(root, name, "/head");
const metric = async (name, key) => {
  const { AdminPort } = json(join(root, name, "network.json"));
  const response = await fetch("http://127.0.0.1:" + AdminPort + "/metrics");
  const line = (await response.text()).split("\n").find((row) => row.startsWith(key + " "));
  return line && Number(line.slice(key.length + 1));
};
const usable = (name) => metric(name, "metis_relay_usable_gateways");
async function inactiveRoute(name) {
  const gateways = await usable(name);
  assert.equal(gateways, 0);
  return { name, gateways, head: await head(name) };
}

async function waitForGateways(name, expected) {
  return waitFor(
    async () => {
      const gateways = await usable(name);
      return gateways === expected && { name, gateways, head: await head(name) };
    },
    name + " with " + expected + " usable gateways",
  );
}

// Sample a full head and the route gauge together over multiple production
// ticks. A single snapshot at lease loss cannot establish a sustained pause.
async function observePause(expected) {
  const start = performance.now();
  const samples = [];
  return waitFor(async () => {
    const current = await head("validator");
    const gateways = await usable("validator");
    assert.equal(gateways, 0);
    assert.deepEqual(current, expected);
    const elapsedMs = Math.floor(performance.now() - start);
    samples.push({ elapsedMs, gateways, head: current });
    return samples.length >= 3 && elapsedMs - samples[0].elapsedMs >= 2500 && samples;
  }, "stationary Validator head without a route");
}

async function saveEvidence(result) {
  await exportHistory(root, ingress, result.resumed.Head.H, join(root, "history"));
  writeFileSync(
    join(root, "evidence.json"),
    JSON.stringify({ ...observations, ...result }, null, 2),
  );
}

const expectedGateways = isPublic ? 2 : 1;
assert.equal(
  new Set(validator.Gateways.map((addr) => addr.split("/").at(-1))).size,
  expectedGateways,
);
assert.equal(validator.RPC.HTTP || validator.RPC.WS || !validator.RPC.IPCDisable, false);
try {
  for (const host of hosts) await start(root, host);
  const config = (height) => rpc("metis_getNativeConfig", toHex(height));
  observations.genesis = await config(0);
  assert.equal(observations.genesis.lastSequencerIndex, null);
  await waitFor(async () => (await rpc("metis_getCommonHead")).H >= 1, "first Validator result");
  observations.initial = await config(1);
  observations.initialQueue = await queueAt(1);
  assert.equal(observations.initial.productionSource, "validator");
  if (handover) await checkHandover(config);
  else if (indexChange) await checkIndexChange();
  else await checkFirstMember(config);
} finally {
  for (const host of hosts.reverse()) await stop(root, host);
}

async function checkFirstMember(config) {
  // Test both a complete lease outage and survival through one gateway.
  const connected = await waitForGateways("validator", expectedGateways);
  if (!isPublic) {
    const relay = await api(root, "relay-a", "/status");
    assert.equal(relay.Role, "gateway");
    assert.equal(relay.SyncMode, "publication");
    assert.equal(relay.State, "receiving_publications");
    assert.ok(relay.Head.H > 0 && relay.LastAdvance && relay.Reason);
  }
  await stop(root, "relay-a");
  const lost = await waitForGateways("validator", expectedGateways - 1);
  const disconnected = lost.head;
  if (isPublic) {
    observations.archiveOnRelayB = await waitFor(async () => {
      const current = await head("archive");
      return current.H > disconnected.H && current;
    }, "relay-b only");
  } else {
    observations.pause = await observePause(disconnected);
    const { State, Production } = await api(root, "validator", "/status");
    assert.equal(State, "waiting_source");
    assert.equal(Production.UsableGateways, 0);
    assert.equal(Production.Stage, "blocked");
    assert.equal(Production.ParentBlockID, disconnected.BlockID);
    assert.ok(Production.Reason);
  }
  const beforeReconnect = await head("validator");
  await start(root, "relay-a");
  const reconnected = await waitForGateways("validator", expectedGateways);
  await waitFor(async () => (await head("relay-a")).H > beforeReconnect.H, "resumed history");
  const restored = await head("relay-a");
  const Production = await waitFor(async () => {
    const { Production: live } = await api(root, "validator", "/status");
    if (!live.FreshOpen.Passed) assert.ok(live.FreshOpen.Reason);
    return (
      live.UsableGateways > 0 &&
      live.FreshOpen.Passed &&
      live.FreshOpen.ParentH >= beforeReconnect.H &&
      live
    );
  }, "successful fresh Open check after gateway rejoin");
  assert.ok(Production.UsableGateways > 0 && Production.FreshOpen.Passed);
  assert.ok(Production.FreshOpen.ParentH >= beforeReconnect.H);
  const retained = await config(disconnected.H);
  const next = await config(beforeReconnect.H + 1);
  assert.deepEqual(retained.Head, disconnected);
  assert.equal(next.productionSource, "validator");
  hosts.push("sequencer-a");
  await start(root, "sequencer-a");
  await waitFor(async () => (await head("sequencer-a")).H >= restored.H, "pre-activation sync");
  const synced = await inactiveRoute("sequencer-a");
  await stop(root, "sequencer-a");
  await send(owner, { to: admin.address, value: 120000000000000000n });
  await send(admin, {
    to: hub,
    data: encodeFunctionData({
      abi: parseAbi(["function authorizeSequencerCreation(address applicant)"]),
      functionName: "authorizeSequencerCreation",
      args: [owner.address],
    }),
  });
  // Keep only the successful pinned preflight, including the raw Hub fee call.
  const reads = {};
  const client = createPublicClient({
    cacheTime: 0,
    transport: custom(
      {
        request: async ({ method, params }) => {
          const result = await rpc(method, ...(params ?? []));
          reads[method] = { params, result };
          return result;
        },
      },
      { retryCount: 0 },
    ),
  });
  const preflight = await waitFor(async () => {
    try {
      return await preflightKeyRequest(client, hub, owner.address, keyID, {
        kind: "create",
        bondGwei: BigInt(manifest.MinBondGwei),
      });
    } catch (err) {
      if (!err.message.includes("CommonHead changed")) throw err;
    }
  }, "consistent creation reads");
  assert.equal(preflight.daFeeWei, BigInt(manifest.KeyRevealDAFeeWei));
  assert.equal(preflight.queued, 0n);
  const submissions = await send(
    owner,
    prepareSequencerCreation(hub, {
      refund: owner.address,
      beneficiary: owner.address,
      keyID,
      bondGwei: BigInt(manifest.MinBondGwei),
      daFeeWei: preflight.daFeeWei,
      tipWei: 37n,
    }),
  );
  assert.deepEqual(submissions, [{ sequence: 1n, applicant: owner.address, kind: 8 }]);
  const sequence = toHex(submissions[0].sequence);
  const pending = await rpc("metis_getRequest", sequence);
  assert.equal(pending.pendingKeyId, keyID);
  const pendingConfig = await config(pending.Head.H);
  const pendingQueue = await queueAt(pending.Head.H);
  assert.equal(pendingConfig.lastSequencerIndex, null);
  if (isPublic) {
    const reply = await api(root, "relay-a", "/", {
      jsonrpc: "2.0",
      id: 1,
      method: "metis_submitKeyPreimage",
      params: [sidecar],
    });
    assert.equal(reply.error.code, -32601);
    observations.gatewayRejection = reply.error;
  }
  observations.submitted = await rpc("metis_submitKeyPreimage", sidecar);
  assert.equal(observations.submitted, true);
  const accepted = await waitFor(async () => {
    const request = await rpc("metis_getRequest", sequence);
    return request.Status === "0x2" && request;
  }, "first activation");
  assert.equal(accepted.Entity, "0x0");
  const sequencer = await rpc("metis_getSequencer", accepted.Entity, toHex(accepted.Head.H));
  const activation = Number(sequencer.createdAt);
  assert.equal(activation, accepted.Head.H);
  const first = await config(activation);
  assert.equal(first.productionSource, "validator");
  assert.equal(first.lastSequencerIndex, "0x0");
  const usage = await usageAt(keyID, activation);
  assert.equal(usage.sequencerIndex, "0x0");
  // All earlier heights were self-built. A second Open proves the first
  // auction closed without installing a block while the member was offline.
  const attempts = await waitFor(async () => {
    const count = await metric("validator", "metis_auction_attempts_total");
    return count >= 2 && count;
  }, "auction retry with the first eligible Sequencer offline");
  const offlineHead = await head("validator");
  assert.deepEqual(offlineHead, first.Head);
  await start(root, "sequencer-a");
  await waitFor(async () => (await rpc("metis_getCommonHead")).H > activation, "first auction");
  const resumed = await config(activation + 1);
  assert.equal(resumed.productionSource, "auction");
  assert.equal(resumed.winningSequencerIndex, "0x0");
  await saveEvidence({
    connected,
    lost,
    disconnected,
    beforeReconnect,
    reconnected,
    restored,
    retained,
    next,
    synced,
    preflight: reads,
    pending,
    pendingConfig,
    pendingQueue,
    accepted,
    sequencer,
    first,
    usage,
    attempts,
    offlineHead,
    resumed,
  });
  console.log({ ingress, activation, auction: resumed.Head.H });
}

async function checkHandover(config) {
  hosts.push(candidate);
  await start(root, candidate);
  await send(owner, { to: admin.address, value: 120000000000000000n });
  const tipWei = 37n;
  const beneficiary = admin.address.toLowerCase();
  const submissions = await send(
    admin,
    prepareValidatorAppointment(hub, {
      beneficiary,
      keyID,
      refund: owner.address,
      daFeeWei: BigInt(manifest.KeyRevealDAFeeWei),
      tipWei,
    }),
  );
  assert.deepEqual(submissions, [{ sequence: 1n, applicant: admin.address, kind: 7 }]);
  const sequence = toHex(submissions[0].sequence);
  const pending = await rpc("metis_getRequest", sequence);
  assert.equal(pending.pendingKeyId, keyID);
  assert.equal(pending.Status, "0x5");
  await waitFor(async () => (await head(candidate)).H >= pending.Head.H, "successor sync");
  const synced = await inactiveRoute(candidate);
  const active = await waitForGateways("validator", expectedGateways);
  const pendingQueue = await queueAt(pending.Head.H);
  const previousUsage = await usageAt(keyID, pending.Head.H);
  assert.equal(previousUsage.inUse, false);
  await stop(root, candidate);
  observations.submitted = await rpc("metis_submitKeyPreimage", sidecar);
  assert.equal(observations.submitted, true);
  const accepted = await waitFor(async () => {
    const item = await rpc("metis_getRequest", sequence);
    return item.Status === "0x2" && item;
  }, "handover activation");
  const activation = accepted.Head.H;
  const outgoing = await config(activation - 1);
  const installed = await config(activation);
  assert.equal(outgoing.ValidatorOperator, manifest.Validator.Key);
  assert.equal(installed.ValidatorOperator, publicKey);
  assert.equal(installed.ValidatorBeneficiary, beneficiary);
  assert.equal(installed.productionSource, "validator");
  const usage = await usageAt(keyID, activation);
  assert.equal(usage.role, "validator");
  const block = (e) => rpc("eth_getBlockByNumber", toHex(e), false);
  const activationBlock = await block(installed.Head.E);
  assert.equal(activationBlock.miner, manifest.Validator.Beneficiary);
  const balance = (e) => rpc("eth_getBalance", manifest.Validator.Beneficiary, toHex(e));
  const balanceBefore = await balance(outgoing.Head.E);
  const balanceAfter = await balance(installed.Head.E);
  assert.equal(BigInt(balanceAfter) - BigInt(balanceBefore), tipWei);
  const retired = await waitForGateways("validator", 0);
  const pause = await observePause(installed.Head);
  await start(root, candidate);
  await waitFor(async () => (await head(ingress)).H > activation, "successor production");
  const resumed = await config(activation + 1);
  assert.equal(resumed.productionSource, "validator");
  const successorBlock = await block(resumed.Head.E);
  assert.equal(successorBlock.miner, beneficiary);
  const oldGateways = await usable("validator");
  assert.equal(oldGateways, 0);
  const successor = await waitForGateways(candidate, expectedGateways);
  await saveEvidence({
    active,
    pending,
    pendingQueue,
    synced,
    previousUsage,
    accepted,
    outgoing,
    installed,
    usage,
    activationBlock,
    balanceBefore,
    balanceAfter,
    retired,
    pause,
    oldGateways,
    successor,
    resumed,
    successorBlock,
  });
  console.log({ ingress, activation, handover: resumed.Head.H });
}

// Both applicants prepare their nodes before the first identity is allocated.
// Sequence 1 wins index 0 while the node configured for 0 is still syncing.
async function checkIndexChange() {
  const other = "sequencer-b";
  hosts.push(candidate, other);
  await start(root, candidate);
  await send(owner, { to: admin.address, value: 120000000000000000n });
  const sequences = [];
  for (const [payer, id] of [
    [owner, concurrent.keyID],
    [admin, keyID],
  ]) {
    await send(admin, {
      to: hub,
      data: encodeFunctionData({
        abi: parseAbi(["function authorizeSequencerCreation(address applicant)"]),
        functionName: "authorizeSequencerCreation",
        args: [payer.address],
      }),
    });
    const submissions = await send(
      payer,
      prepareSequencerCreation(hub, {
        refund: payer.address,
        beneficiary: payer.address,
        keyID: id,
        bondGwei: BigInt(manifest.MinBondGwei),
        daFeeWei: BigInt(manifest.KeyRevealDAFeeWei),
        tipWei: 37n,
      }),
    );
    assert.deepEqual(submissions, [
      { sequence: BigInt(sequences.length + 1), applicant: payer.address, kind: 8 },
    ]);
    sequences.push(submissions[0].sequence);
  }
  const request = (seq) => rpc("metis_getRequest", toHex(seq));
  const pending = await Promise.all(sequences.map(request));
  assert.deepEqual(
    pending.map((r) => r.Status),
    ["0x5", "0x5"],
  );
  await waitFor(async () => (await head(candidate)).H >= pending[1].Head.H, "inactive node sync");
  const synced = await inactiveRoute(candidate);
  const pendingQueue = await queueAt(pending[1].Head.H);
  const previousUsage = await Promise.all(
    [concurrent.keyID, keyID].map((id) => usageAt(id, pending[1].Head.H)),
  );
  assert.ok(previousUsage.every((usage) => !usage.inUse));
  observations.firstSubmitted = await rpc("metis_submitKeyPreimage", concurrent.sidecar);
  assert.equal(observations.firstSubmitted, true);
  const accept = async (seq) =>
    waitFor(async () => {
      const r = await request(seq);
      return r.Status === "0x2" && r;
    }, "activation of request " + seq);
  const first = await accept(sequences[0]);
  assert.equal(first.Entity, "0x0");
  await waitFor(
    async () => (await head(candidate)).H >= first.Head.H,
    "conflicting index observed",
  );
  const conflicting = await inactiveRoute(candidate);
  observations.submitted = await rpc("metis_submitKeyPreimage", sidecar);
  assert.equal(observations.submitted, true);
  async function configure(name, id, accepted) {
    const usage = await usageAt(id, accepted.Head.H);
    assert.equal(usage.role, "sequencer");
    assert.equal(usage.sequencerIndex, accepted.Entity);
    const path = join(root, name, "network.json");
    const cfg = json(path);
    const previousIndex = cfg.Index;
    assert.notEqual(previousIndex, Number(accepted.Entity));
    // Exercise the operator CLI against members started by this script.
    const memberArgs = [name, "--dir", root, ...(isPublic ? ["--public"] : [])];
    execFileSync(process.execPath, ["tools/devnet/network.mjs", "stop", ...memberArgs]);
    cfg.Index = Number(accepted.Entity);
    writeFileSync(path, JSON.stringify(cfg));
    execFileSync(process.execPath, ["tools/devnet/network.mjs", "start", ...memberArgs]);
    assert.deepEqual(json(path), cfg);
    const route = await waitForGateways(name, expectedGateways);
    return { previousIndex, index: cfg.Index, usage, route };
  }
  const firstRoute = await configure(other, concurrent.keyID, first);
  const second = await accept(sequences[1]);
  assert.equal(second.Entity, "0x1");
  const secondRoute = await configure(candidate, keyID, second);
  // Keep both members available to honor any Bid already in flight.
  const parent = await head("validator");
  const resumed = await waitFor(async () => {
    const state = await rpc("metis_getNativeConfig");
    return state.Head.H > parent.H && state.winningSequencerIndex === "0x1" && state;
  }, "auction after correcting the permanent index");
  await saveEvidence({
    pending,
    pendingQueue,
    synced,
    previousUsage,
    first,
    conflicting,
    firstRoute,
    second,
    secondRoute,
    parent,
    resumed,
  });
  console.log({ ingress, first: first.Head.H, second: second.Head.H, corrected: resumed.Head.H });
}
