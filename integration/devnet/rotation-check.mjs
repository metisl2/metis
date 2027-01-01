// Real public owner request, successor signing key and independently installed source projection.
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, writeFileSync, rmSync } from "node:fs";
import { join } from "node:path";
import { tmpdir } from "node:os";
import {
  createPublicClient,
  custom,
  decodeEventLog,
  keccak256,
  parseAbi,
  toEventSelector,
  toHex,
} from "viem";
import { queuedRequests } from "../../sdk/native.ts";
import { encodeAuctionParameters } from "../../sdk/execution.ts";
import { privateKeyToAccount } from "viem/accounts";
import {
  getKeyRevealDAFee,
  keyRevealFeeSubmitted,
  prepareSequencerKeyRotation,
} from "../../sdk/key-reveal.ts";
import {
  api,
  prepareFixture,
  start,
  stop,
  waitFor,
  publicNodes,
} from "../../tools/devnet/network.mjs";

const root = mkdtempSync(join(tmpdir(), "metis-rotation-"));
const json = (p) => JSON.parse(readFileSync(p));
const anchorMaturitySeconds = 10;
const manifest = json("spec/genesis/manifest.json");
const {
  L2RequestHub: hub,
  L2DepositEscrow: escrow,
  L2OperationsVault: operationsVault,
} = json("spec/protocol/v1.json").SystemAddresses;
const admin = privateKeyToAccount(toHex(4, { size: 32 }));
const owner = privateKeyToAccount(toHex(3, { size: 32 }));
const newKey = toHex(9, { size: 32 });
const next = privateKeyToAccount(newKey);
const rpc = async (name, method, ...params) => {
  const r = await api(root, name, "/", { jsonrpc: "2.0", id: 1, method, params });
  if (r.error) throw Error(method + ": " + r.error.message);
  return r.result;
};
const role = () => rpc("full", "metis_getSequencer", "0x0");
const failures = [];
try {
  prepareFixture(root, "25600", true);
  const validatorConfig = join(root, "validator", "operator.json");
  writeFileSync(
    validatorConfig,
    JSON.stringify({ ...json(validatorConfig), L1AnchorMaturity: `${anchorMaturitySeconds}s` }),
  );
  for (const name of ["relay-a", "relay-b", "archive", "full", "validator"])
    await start(root, name, join(root, "source"), 1);
  await waitFor(
    async () => (await api(root, "full", "/head")).H === 1,
    "Full installs archived prefix",
  );
  const history = json(join(root, "source", "2.history.json"));
  const initialSource = (await api(root, "full", "/status")).L1Source;
  assert.ok(initialSource.ExecutionNumber < Number(BigInt(history.Evidence.header.number)));
  await stop(root, "validator");
  execFileSync("go", [
    "run",
    "./cmd/metis-node",
    "history",
    "l1",
    "import",
    "--network",
    join(root, "source"),
    "--l1-history-dir",
    join(root, "validator", "genesis", "cl"),
    "--seed-source-anchor",
    join(root, "source", "1.history.json"),
    join(root, "source", "2.history.json"),
  ]);
  for (const name of ["sequencer-a", "sequencer-b"]) {
    await start(root, name);
    await waitFor(
      async () => (await api(root, name, "/head")).H === 1,
      "sequencer installs prefix",
    );
  }
  const before = await role();
  assert.equal(before.owner.toLowerCase(), owner.address.toLowerCase());
  assert.equal(before.operator, manifest.Sequencers[0].Key);
  assert.equal(before.operatorAlgorithm, manifest.Sequencers[0].Algorithm);
  assert.equal(await rpc("full", "metis_getSequencer", "0x2"), null);
  const custody = await rpc("full", "metis_getCustody");
  assert.deepEqual(custody.head, before.head);
  const other = await rpc("full", "metis_getSequencer", "0x1");
  assert.equal(
    BigInt(custody.bidBalanceGwei),
    BigInt(before.bidBalanceGwei) + BigInt(other.bidBalanceGwei),
  );
  assert.equal(BigInt(custody.bondGwei), BigInt(before.activeGwei) + BigInt(other.activeGwei));
  const member = join(root, "sequencer-a");
  const configPath = join(member, "operator.json");
  const config = json(configPath);
  const keyFile = "successor.json";
  const keyArgs = [
    "--key-file",
    join(member, keyFile),
    "--password-file",
    join(member, config.PasswordFile),
    "--instance",
    manifest.Instance,
  ];
  execFileSync("go", [
    "run",
    "./cmd/metis-key",
    "generate",
    "--algorithm",
    "ml-dsa-65",
    "--light",
    ...keyArgs.slice(0, 4),
  ]);
  const nativeKey = (action, ...args) =>
    execFileSync("go", ["run", "./cmd/metis-key", "native", action, ...keyArgs, ...args], {
      encoding: "utf8",
    }).trim();
  const {
    Algorithm: algorithm,
    PublicKey: operator,
    KeyID: keyID,
  } = JSON.parse(nativeKey("public"));
  const nonce = Number(
    BigInt(await rpc("full", "eth_getTransactionCount", owner.address, "latest")),
  );
  const client = createPublicClient({
    transport: custom({ request: ({ method, params = [] }) => rpc("full", method, ...params) }),
  });
  const daFeeWei = await getKeyRevealDAFee(client, hub);
  assert.equal(daFeeWei, BigInt(manifest.KeyRevealDAFeeWei));
  assert.equal(await getKeyRevealDAFee(client, hub, BigInt(before.head.E)), daFeeWei);
  const tipWei = 37n;
  const refund = next.address;
  const rotation = prepareSequencerKeyRotation(hub, {
    daFeeWei,
    sequencerIndex: 0n,
    keyID,
    refund,
    tipWei,
  });
  const hubABI = parseAbi(["function BATCH_SIZE() view returns (uint256)"]);
  const prefixLength = Number(
    await client.readContract({ address: hub, abi: hubABI, functionName: "BATCH_SIZE" }),
  );
  assert.equal(prefixLength, 16);
  const gas = 2_000_000n;
  const transaction = {
    chainId: manifest.ChainID,
    type: "eip1559",
    gas,
    maxFeePerGas: 3_000_000_000n,
    maxPriorityFeePerGas: 6n,
  };
  assert.equal(manifest.HubOwner.toLowerCase(), admin.address.toLowerCase());
  const funding = await owner.signTransaction({
    ...transaction,
    nonce,
    to: admin.address,
    value: 120_000_000_000_000_000n,
  });
  const fundingHash = await rpc("full", "eth_sendRawTransaction", funding);
  await start(root, "validator", join(root, "source"), 1);
  for (const name of ["sequencer-a", "sequencer-b", "full"]) {
    const funded = await waitFor(
      () => rpc(name, "eth_getTransactionReceipt", fundingHash),
      "Hub administrator funded",
    );
    assert.equal(funded.status, "0x1");
  }
  await stop(root, "validator");
  const parent = await api(root, "sequencer-a", "/head");
  const rotationNonce = nonce + 1;
  const adminNonce = Number(
    BigInt(await rpc("full", "eth_getTransactionCount", admin.address, "latest")),
  );
  const tx = await owner.signTransaction({ ...transaction, ...rotation, nonce: rotationNonce });
  const budget = await rpc("sequencer-a", "metis_estimateTransactionFees", owner.address, tx);
  assert.equal(budget.parentBlockId, parent.BlockID);
  assert.ok(BigInt(budget.gas) <= gas);
  const unchangedPolicy = encodeAuctionParameters({
    minBondGwei: BigInt(manifest.MinBondGwei),
    maxBidGwei: BigInt(manifest.MaxBidGwei),
    slashBPS: BigInt(manifest.Economics.SlashBPS),
    maxBondGwei: BigInt(manifest.MaxBondGwei),
    maxBondBoostBPS: BigInt(manifest.MaxBondBoostBPS),
  });
  const prefixHashes = [];
  for (let i = 0; i < prefixLength; i++) {
    const raw = await admin.signTransaction({
      ...transaction,
      maxPriorityFeePerGas: 7n,
      to: hub,
      data: unchangedPolicy,
      nonce: adminNonce + i,
    });
    prefixHashes.push(await rpc("full", "eth_sendRawTransaction", raw));
  }
  const hash = await rpc("full", "eth_sendRawTransaction", tx);
  await waitFor(async () => {
    const next = await Promise.all(
      ["sequencer-a", "sequencer-b"].map(async (name) => {
        const pending = (sender) => rpc(name, "eth_getTransactionCount", sender, "pending");
        return (
          BigInt(await pending(owner.address)) === BigInt(rotationNonce + 1) &&
          BigInt(await pending(admin.address)) === BigInt(adminNonce + prefixLength)
        );
      }),
    );
    return next.every(Boolean);
  }, "both Sequencers have the complete Hub prefix and rotation");
  await start(root, "validator", join(root, "source"), 1);
  const receipt = await waitFor(
    () => rpc("full", "eth_getTransactionReceipt", hash),
    "mined key rotation",
  );
  assert.equal(receipt.status, "0x1");
  const submissionBlock = await rpc("full", "eth_getBlockByHash", receipt.blockHash, false);
  assert.deepEqual(submissionBlock.transactions, [...prefixHashes, hash]);
  const submittedTopic = toEventSelector(keyRevealFeeSubmitted);
  const submitted = receipt.logs.find(
    (log) => log.address.toLowerCase() === hub.toLowerCase() && log.topics[0] === submittedTopic,
  );
  assert.ok(submitted, "rotation receipt records the DA Fee payment and Tip lock");
  const { args: submittedFee } = decodeEventLog({ abi: [keyRevealFeeSubmitted], ...submitted });
  assert.equal(submittedFee.payer.toLowerCase(), owner.address.toLowerCase());
  assert.equal(submittedFee.refund.toLowerCase(), refund.toLowerCase());
  assert.equal(submittedFee.daFee, daFeeWei);
  assert.equal(submittedFee.tip, tipWei);
  const submissions = queuedRequests(hub, receipt.logs);
  assert.deepEqual(submissions, [
    { sequence: submittedFee.sequence, applicant: owner.address, kind: 12 },
  ]);
  const sequence = toHex(submissions[0].sequence);
  assert.deepEqual(await rpc("full", "metis_getSequencer", "0x0", "0x1"), before);
  assert.deepEqual(await rpc("full", "metis_getCustody", "0x1"), custody);
  const pending = await waitFor(async () => {
    const r = await rpc("full", "metis_getRequest", sequence);
    return r?.pendingKeyId === keyID && r;
  }, "pending consensus KeyID");
  assert.equal(pending.keyRevealFee.status, "0x2");
  assert.equal(pending.keyRevealFee.refund.toLowerCase(), refund.toLowerCase());
  assert.equal(BigInt(pending.keyRevealFee.refundableWei), 0n);
  assert.equal(
    BigInt(pending.expiresAtH) - BigInt(pending.pendingSinceH),
    BigInt(manifest.Economics.KeyRevealTimeout),
  );
  assert.deepEqual(pending.keyRevealFee.head, pending.Head);
  assert.equal(BigInt(pending.keyRevealFee.tipWei), tipWei);
  assert.deepEqual(
    await rpc("full", "metis_getKeyRevealFee", sequence, toHex(pending.Head.H)),
    pending.keyRevealFee,
  );
  const pendingRole = await role();
  assert.equal(pendingRole.operator, before.operator);
  assert.equal(pendingRole.pendingKeySequence, sequence);
  const sidecar = nativeKey("reveal", "--hub", hub, "--sequence", String(BigInt(pending.Sequence)));
  assert.equal(await rpc("full", "metis_submitKeyPreimage", sidecar), true);
  const envelope = Buffer.from(sidecar.slice(2), "hex");
  const publicKeyOffset = envelope.readUInt32LE(74);
  const proofOffset = envelope.readUInt32LE(78);
  assert.equal(publicKeyOffset, 82);
  assert.equal(`0x${envelope.subarray(10, 42).toString("hex")}`, keyID);
  assert.equal(`0x${envelope.subarray(publicKeyOffset, proofOffset).toString("hex")}`, operator);
  const proof = envelope.subarray(proofOffset);
  const proofLength = Buffer.alloc(4);
  proofLength.writeUInt32LE(proof.length);
  const domain = Buffer.alloc(32);
  domain.write("METIS_KEY_REVEAL_POP");
  assert.equal(
    `0x${envelope.subarray(42, 74).toString("hex")}`,
    keccak256(Buffer.concat([domain, proofLength, proof])),
  );
  const rotated = await waitFor(async () => {
    const current = await role();
    return current.operator === operator && current;
  }, "rotated public operator");
  let revealHeight = pending.Head.H + 1;
  while (revealHeight < rotated.head.H) {
    if ((await rpc("full", "metis_getSequencer", "0x0", toHex(revealHeight))).operator === operator)
      break;
    revealHeight++;
  }
  const accepted = await rpc("full", "metis_getRequest", pending.Sequence, toHex(revealHeight));
  assert.equal(accepted.Status, "0x2");
  assert.equal(accepted.keyRevealFee.status, "0x3");
  assert.deepEqual(accepted.keyRevealFee.head, accepted.Head);
  assert.equal(accepted.keyRevealFee.tipWei, pending.keyRevealFee.tipWei);
  const revealBlock = await rpc("full", "eth_getBlockByNumber", toHex(accepted.Head.E), false);
  assert.ok(BigInt(receipt.blockNumber) < BigInt(revealBlock.number));
  assert.deepEqual(revealBlock.transactions, []);
  const delta = async (address) => {
    const balances = await Promise.all(
      [revealBlock.parentHash, revealBlock.hash].map((blockHash) =>
        rpc("full", "eth_getBalance", address, { blockHash, requireCanonical: true }),
      ),
    );
    return BigInt(balances[1]) - BigInt(balances[0]);
  };
  assert.equal(await delta(escrow), -tipWei);
  assert.equal(await delta(operationsVault), 0n);
  const prior = await rpc("full", "metis_getCustody", toHex(revealHeight - 1));
  const reward = BigInt(manifest.Economics.FixedRewardGwei);
  const paid = BigInt(prior.rewardPoolGwei) >= reward ? reward : 0n;
  assert.equal(await delta(revealBlock.miner), tipWei + paid * 1_000_000_000n);
  const { Flows } = await rpc("full", "metis_getFeeVaults", {
    blockHash: revealBlock.hash,
    requireCanonical: true,
  });
  assert.equal(BigInt(Flows.OperationsVault.KeyRevealFees), 0n);
  const submissionFlows = await rpc("full", "metis_getFeeVaults", {
    blockHash: receipt.blockHash,
    requireCanonical: true,
  });
  assert.equal(BigInt(submissionFlows.Flows.OperationsVault.KeyRevealFees), daFeeWei);
  assert.ok(BigInt(submissionFlows.Flows.OperationsVault.DAFeeWei) > 0n);
  const submissionHeight = submissionFlows.InstalledAt.H;
  const queued = await rpc("full", "metis_getKeyRevealFee", sequence, toHex(submissionHeight));
  assert.equal(queued.status, "0x1");
  const queuedRequest = await rpc("full", "metis_getRequest", sequence, toHex(submissionHeight));
  assert.equal(queuedRequest.phase, "queued");
  assert.equal(queuedRequest.Status, null);
  assert.equal(queuedRequest.Entity, "0x0");
  assert.deepEqual(queuedRequest.keyRevealFee, queued);
  assert.equal(pending.phase, "consumed");
  const admission = await rpc("full", "metis_getRequest", sequence, pending.pendingSinceH);
  assert.ok(BigInt(receipt.blockNumber) < BigInt(admission.Head.E));
  const admissionFlows = await rpc("full", "metis_getFeeVaults", {
    blockNumber: toHex(admission.Head.E),
  });
  assert.equal(BigInt(admissionFlows.Flows.OperationsVault.KeyRevealFees), 0n);
  assert.equal(BigInt(admissionFlows.Flows.OperationsVault.DAFeeWei), 0n);
  assert.equal(BigInt(Flows.OperationsVault.DAFeeWei), 0n);
  const signed = await rpc("full", "metis_getSignedRecord", toHex(revealHeight));
  assert.ok(
    signed.includes(envelope.toString("hex")),
    "signed archive retains the detached Sidecar",
  );
  const replay = await rpc("full", "metis_getReplayRecord", toHex(revealHeight));
  assert.ok(
    replay.includes(envelope.subarray(0, 74).toString("hex")),
    "replay retains the exact commitment",
  );
  assert.ok(!replay.includes(operator.slice(2)), "replay excludes the public-key preimage");
  assert.ok(!replay.includes(proof.toString("hex")), "replay excludes the PoP preimage");
  const sha256 = (bytes) => createHash("sha256").update(bytes).digest();
  // EIP-7685 commits to one family here, holding one 74-byte reveal commitment.
  const family = Buffer.concat([Buffer.from("72", "hex"), envelope.subarray(0, 74)]);
  assert.equal(revealBlock.requestsHash, "0x" + sha256(sha256(family)).toString("hex"));
  const projection = await waitFor(
    async () => {
      const s = await api(root, "full", "/status");
      return (
        s.L1Source.ExecutionNumber === Number(BigInt(history.Evidence.header.number)) &&
        s.L1Source.Applied === s.L1Source.Published &&
        s
      );
    },
    "successor NORMAL applies updated L1 projection",
    120_000,
  );
  const key = history.Evidence.header.hash;
  const selection = readFileSync(join(root, "validator", "node.log"), "utf8")
    .split("\n")
    .find(
      (line) =>
        line.includes('msg="L1 UPDATE selected"') &&
        line.includes(` execution_number=${projection.L1Source.ExecutionNumber} `),
    );
  assert.ok(selection, "Validator selected the projected Anchor");
  const selectionSeconds = (field) => {
    const seconds = Number(new RegExp(`\\b${field}=(\\S+)`).exec(selection)?.[1]);
    assert.ok(Number.isFinite(seconds), `Expected numeric ${field} in ${selection}`);
    return seconds;
  };
  const candidateAgeSeconds = selectionSeconds("candidate_age_seconds");
  const candidateMaturitySeconds = selectionSeconds("candidate_maturity_seconds");
  const minPublishIntervalSeconds = selectionSeconds("min_publish_interval_seconds");
  assert.equal(minPublishIntervalSeconds, 5);
  assert.equal(candidateMaturitySeconds, anchorMaturitySeconds);
  assert.ok(candidateAgeSeconds >= anchorMaturitySeconds);
  const installed = await rpc("full", "metis_getPublishedAnchor", toHex(projection.Head.H), key);
  assert.deepEqual(installed.Head, projection.Head);
  assert.equal(installed.ExecutionNumber, projection.L1Source.ExecutionNumber);
  assert.equal(installed.StateRoot, history.Evidence.header.stateRoot);
  assert.equal(await rpc("full", "metis_getPublishedAnchor", "0x1", key), null);
  // Submit consecutive nonces around the route change and late archive replay.
  const transferGas = BigInt(
    await rpc("full", "eth_estimateGas", {
      from: owner.address,
      to: next.address,
      value: "0x1",
    }),
  );
  let nextNonce = rotationNonce + 1;
  let peakOutstanding = 0;
  const started = performance.now();
  const pendingTransfers = [];
  const enqueueTransfers = async () => {
    for (let i = 0; i < 3; i++) {
      const raw = await owner.signTransaction({
        chainId: manifest.ChainID,
        type: "eip1559",
        nonce: nextNonce++,
        gas: transferGas,
        maxFeePerGas: 3000000000n,
        maxPriorityFeePerGas: 6n,
        to: next.address,
        value: 1n,
      });
      const id = await rpc("full", "eth_sendRawTransaction", raw);
      assert.equal(id, keccak256(raw));
      pendingTransfers.push(id);
    }
    const installedNonce = Number(
      BigInt(await rpc("full", "eth_getTransactionCount", owner.address, "latest")),
    );
    peakOutstanding = Math.max(peakOutstanding, nextNonce - installedNonce);
  };
  await enqueueTransfers();
  await stop(root, "relay-a");
  await stop(root, "sequencer-a");
  const boundary = await api(root, "full", "/head");
  const successorJournal = "signer-successor";
  mkdirSync(join(member, successorJournal), { mode: 0o700 });
  writeFileSync(
    configPath,
    JSON.stringify({
      ...config,
      KeyFile: keyFile,
      Algorithm: algorithm,
      PublicKey: operator,
      SignerJournal: successorJournal,
    }),
    { mode: 0o600 },
  );
  await start(root, "sequencer-a");
  await enqueueTransfers();
  // Scan every installed execution block so a fast successor cannot hide the rotation.
  let cursor = boundary.E;
  const rotatedBlock = await waitFor(async () => {
    const latest = (await api(root, "full", "/head")).E;
    while (cursor < latest) {
      const block = await rpc("full", "eth_getBlockByNumber", toHex(++cursor), false);
      if (block.miner.toLowerCase() === before.beneficiary.toLowerCase()) return block;
    }
    return false;
  }, "replacement operator produces NORMAL through secondary relay");
  await start(root, "archive-b");
  await enqueueTransfers();
  // Restore the primary path before taking the backup offline.
  await start(root, "relay-a");
  const restoredAt = (await api(root, "full", "/head")).H;
  await waitFor(
    async () => (await api(root, "relay-a", "/head")).H >= restoredAt,
    "restored Gateway catches up",
  );
  await stop(root, "relay-b");
  await enqueueTransfers();
  for (const id of pendingTransfers) {
    const mined = await waitFor(
      () => rpc("full", "eth_getTransactionReceipt", id),
      "public transaction after relay change",
    );
    assert.equal(mined.status, "0x1");
  }
  const seconds = (performance.now() - started) / 1000;
  const h = await api(root, "full", "/head");
  await waitFor(
    async () => (await api(root, "archive-b", "/head")).H >= h.H,
    "new Archive catches live network",
  );
  for (let height = 1; height <= h.H; height++) {
    const [primary, replica] = await Promise.all(
      ["full", "archive-b"].map((name) => api(root, name, "/archive/" + height)),
    );
    assert.deepEqual(replica.Head, primary.Head);
  }
  const finalSource = await rpc("full", "metis_getPublishedAnchor", toHex(h.H), key);
  assert.equal(await rpc("archive-b", "metis_getSignedRecord", toHex(revealHeight)), signed);
  assert.ok(
    (await rpc("archive-b", "metis_getSequencer", "0x0", toHex(revealHeight))).operator ===
      operator,
    "late Archive independently installs the successor key",
  );
  assert.equal(finalSource.AnchorRoot, installed.AnchorRoot);
  assert.equal(
    await rpc("full", "eth_getTransactionCount", owner.address, "latest"),
    toHex(nextNonce),
  );
  assert.equal((await role()).operator, operator);
  console.log(
    JSON.stringify({
      rotation: hash,
      submissionHeight,
      admissionHeight: admission.Head.H,
      revealHeight,
      revealRequestsHash: revealBlock.requestsHash,
      keyRevealDAFeeWei: String(daFeeWei),
      keyRevealTipWei: String(tipWei),
      confirmedTransfers: pendingTransfers.length,
      peakOutstanding,
      finalOutstanding: 0,
      confirmedPerSecond: Number((pendingTransfers.length / seconds).toFixed(3)),
      applied: projection.L1Source.ExecutionNumber,
      anchorMaturitySeconds,
      minPublishIntervalSeconds,
      candidateAgeSeconds,
      replayedHeight: h.H,
      replacementExecution: rotatedBlock.number,
    }),
  );
} catch (err) {
  failures.push(err);
}
for (const result of await Promise.allSettled(publicNodes.map((n) => stop(root, n))))
  if (result.status === "rejected") failures.push(result.reason);
if (failures.length) throw new AggregateError(failures, "rotation acceptance: " + root);
rmSync(root, { recursive: true, force: true });
