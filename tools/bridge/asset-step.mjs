// Source and target transactions for a fresh, independently registered asset mapping.
import { bridgeOwner, deployer } from "./accounts.mjs";
import { existsSync } from "node:fs";
import { execFileSync } from "node:child_process";
import assert from "node:assert/strict";
import {
  encodeAbiParameters,
  decodeAbiParameters,
  decodeFunctionData,
  keccak256,
  parseAbiParameters,
  parseEventLogs,
  stringToHex,
  zeroAddress,
  zeroHash,
  toHex,
} from "viem";
import { privateKeyToAccount } from "viem/accounts";
import { bridgeRootIdentityID } from "@metisl2/sdk/bridge";
import { bootstrap, routeSlot, single } from "./openings.mjs";
import { standardTokenDeployment } from "./standard-token.mjs";
import { acceptedSlots } from "../da/accepted-layout.mjs";
const tag = (name) => keccak256(stringToHex("METIS_" + name + "_V1"));
const digest = (types, args) => keccak256(encodeAbiParameters(parseAbiParameters(types), args));
const delivered = 1234567n,
  pending = 271n,
  returned = 4567n,
  pendingReturn = 127n;
// Passive accounts isolate principal from both chains' gas payments.
const l1Recipient = "0x000000000000000000000000000000000000b101",
  l1Refund = "0x000000000000000000000000000000000000b102",
  l2Recipient = "0x000000000000000000000000000000000000b201",
  l2Refund = "0x000000000000000000000000000000000000b202";
export async function assetStep({
  action,
  worker,
  cfg,
  m,
  a,
  route,
  l1,
  l2,
  owners,
  file,
  load,
  save,
  sign,
  signed,
  txL1,
  opening,
  calldata,
  read,
  origin,
  originID,
  readySlot,
  parsed,
  cli,
  abi,
}) {
  const retirementWorker = privateKeyToAccount(toHex(11, { size: 32 })).address;
  const address = deployer.address;
  const sendL1 = (owner, name, to, method, args) =>
    txL1({ to, data: calldata(name, method, args) }, bridgeOwner(owner));
  const kind = process.env.METIS_BRIDGE_ASSET ?? "asset";
  assert(["asset", "eth", "metis"].includes(kind));
  const eth = kind === "eth",
    metis = kind === "metis",
    native = eth || metis;
  const mixed = process.env.METIS_BRIDGE_MIXED === "1";
  const versions = [1, 2];
  const assetType = eth ? 1 : metis ? 2 : 3;
  const l1Token = eth ? zeroAddress : metis ? cfg.l1MetisToken : cfg.l1Token;
  const readL1Token = (who) =>
    eth
      ? l1.getBalance({ address: who, blockTag: "latest" })
      : read(l1, "DevelopmentERC20", l1Token, "balanceOf", [who]);
  const browserRefund = (direction, sourceHash, id) =>
    JSON.parse(
      execFileSync(
        "node",
        ["bridge-spa/e2e/refund-wallet.ts", file("."), direction, sourceHash, id],
        { encoding: "utf8", stdio: ["ignore", "pipe", "inherit"] },
      ),
    );
  const events = (client, name, address, eventName) =>
    client.getContractEvents({ address, abi: abi(name), eventName, fromBlock: 0n, strict: true });
  const refundIndex = () => {
    const dir = file("refund-index");
    const flags = ["--db", dir, "--network", file("source")];
    const { el1, bn1 } = load(file("sources.json"));
    const { l2RPC } = load(file("wallet-route.json"));
    execFileSync("go", ["run", "./cmd/metis-executor", "index", "metis", "--rpc", l2RPC, ...flags]);
    execFileSync("go", [
      "run",
      "./cmd/metis-executor",
      "index",
      "ethereum",
      "--execution",
      el1,
      "--beacon",
      bn1,
      ...flags,
    ]);
    return dir;
  };
  const accepted = async (name) => {
    const { height, acceptedID } = load(file(name + ".accepted.json"));
    const [record, id] = await read(l1, "L1Settlement", cfg.settlement, "readAcceptedRecord", [
      BigInt(height),
    ]);
    assert.equal(id, acceptedID);
    return { height: BigInt(height), id, record };
  };
  async function releaseEpoch(epoch, { height, id, record }) {
    const { id: instance, domain, bridgeVersion } = cfg.outboxInstances.m2e;
    const release = load(file("static-execute-" + epoch + ".json"));
    const {
      functionName,
      args: [[range]],
    } = decodeFunctionData({ abi: abi("L1BridgeDispatcher"), data: release.data });
    assert.equal(functionName, "executeMessages");
    const { rootCount: count, rootProof } = range;
    const capacity = BigInt(m.GenericBridge.EpochCapacity),
      start = BigInt(epoch) * capacity;
    assert.equal(count, native ? 1n : BigInt(2 + epoch));
    assert.equal(range.startNonce, start);
    const root =
      epoch === 0
        ? await read(l2, "L2Outbox", a.L2Outbox, "sealedRoot", [0n])
        : record.postAnchor.outbox.root;
    const [h, i, ...paths] = decodeAbiParameters(
      parseAbiParameters(epoch === 0 ? "uint64,bytes32,bytes[],bytes[],bytes[]" : "uint64,bytes32"),
      rootProof,
    );
    assert.equal(h, height);
    assert.equal(i, id);
    for (const path of paths) assert(path.length);
    await txL1(release);
    await txL1(release);
    const rootID = bridgeRootIdentityID({
      sourceDomain: domain,
      bridgeVersion,
      epochCapacity: capacity,
      epoch: BigInt(epoch),
      epochStartNonce: start,
      epochCount: count - start,
      rootGlobalCount: count,
      root,
    });
    const authenticated = await read(
      l1,
      "L1BridgeDispatcher",
      cfg.l1Dispatcher,
      "authenticatedRoots",
      [count, root],
    );
    assert.equal(authenticated, keccak256(rootProof));
    return { instance, domain, epoch, rootID, count };
  }
  if (action === "asset-deploy") {
    let token = eth ? a.L2ETH : a.L2NativeReserve;
    if (!native) {
      const deployment = standardTokenDeployment(
        route.genesisHash,
        l1Token,
        "Bridged Development USD",
        "bDUSD",
        6,
      );
      token = deployment.address;
      if (!(await l2.getCode({ address: token })))
        await sign(3, deployment.factory, deployment.data);
    }
    await sign(3, worker, "0x", 80000000000000000n);
    save("asset-addresses.json", { token });
    return;
  }
  const addresses = load(file("asset-addresses.json"));
  const token = eth ? a.L2ETH : metis ? a.L2NativeReserve : addresses.token;
  const readL2Token = (who) =>
    metis
      ? l2.getBalance({ address: who, blockTag: "latest" })
      : read(l2, "BridgedERC20", token, "balanceOf", [who]);
  const source = await read(l1, "L1BridgeHub", cfg.l1Hub, "sourceDomain");
  const outbound = await read(l2, "L2Outbox", a.L2Outbox, "sourceDomain");
  assert.equal(source, await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "sourceDomain"));
  assert.equal(outbound, cfg.outboxInstances.m2e.domain);
  const changeAssetFee = async (amount) => {
    const before = await read(l1, "L1BridgeHub", cfg.l1Hub, "feeVersion");
    const receipt = await sendL1(owners.outboxOwner, "L1BridgeHub", cfg.l1Hub, "setFees", [
      1n,
      1n,
      1n,
      amount,
    ]);
    const logs = parseEventLogs({
      abi: abi("L1BridgeHub"),
      eventName: "FeesChanged",
      strict: true,
      logs: receipt.logs,
    });
    assert.equal(logs.length, 1);
    const { args, transactionHash } = logs[0];
    assert.equal(args.version, before + 1n);
    assert.deepEqual(
      [args.baseFee, args.bytePrice, args.gasPrice, args.assetFee],
      [1n, 1n, 1n, amount],
    );
    const at = (functionName, args = []) =>
      l1.readContract({
        address: cfg.l1Hub,
        abi: abi("L1BridgeHub"),
        functionName,
        args,
        blockNumber: receipt.blockNumber,
      });
    assert.equal(await at("assetFee"), amount);
    assert.equal(await at("feeVersion"), args.version);
    return { ...args, transactionHash };
  };
  if (action === "asset-register") {
    const code = async (client, address) => keccak256(await client.getCode({ address }));
    const domain = await read(l1, "AssetMappingRegistry", cfg.l1Registry, "assetDomain");
    assert.equal(
      domain,
      await read(l2, "AssetMappingRegistry", a.L2AssetMappingRegistry, "assetDomain"),
    );
    const commitments = [];
    const l1CodeHash = eth ? zeroHash : await code(l1, l1Token),
      l2CodeHash = await code(l2, token);
    for (const generation of versions) {
      const mapping = {
        l1Token,
        l2Asset: token,
        generation,
        directions: 3,
        decimals: native ? 18 : 6,
        l1CodeHash,
        l2CodeHash,
      };
      const c = digest(
        "bytes32,bytes32,uint8,(address l1Token,address l2Asset,uint32 generation,uint8 directions,uint8 decimals,bytes32 l1CodeHash,bytes32 l2CodeHash)",
        [tag("ASSET_MAPPING"), domain, assetType, mapping],
      );
      // Keep each generation journaled separately across a ceremony restart.
      const receipt = await sendL1(
        owners.registryOwner,
        "AssetMappingRegistry",
        cfg.l1Registry,
        "register",
        [[mapping]],
      );
      const logs = parseEventLogs({
        abi: abi("AssetMappingRegistry"),
        eventName: "AssetRegistered",
        strict: true,
        logs: receipt.logs,
      });
      assert.equal(logs.length, 1);
      assert.equal(logs[0].args.commitment, c);
      assert.equal(logs[0].args.kind, assetType);
      commitments.push(c);
      await sign(
        3,
        a.L2AssetMappingRegistry,
        calldata("AssetMappingRegistry", "register", [[mapping]]),
      );
    }
    save("asset-" + kind + "-routes.json", { l1Token, token, commitments });
    return;
  }
  const { commitments } = load(file("asset-" + kind + "-routes.json"));
  const [asset, successor] = commitments;
  assert.notEqual(asset, successor);
  for (const [i, c] of commitments.entries()) {
    const left = await read(l1, "AssetMappingRegistry", cfg.l1Registry, "route", [c]);
    const right = await read(l2, "AssetMappingRegistry", a.L2AssetMappingRegistry, "route", [c]);
    assert.deepEqual(left, right);
    assert.deepEqual(
      left.map((x) => (typeof x === "string" ? x.toLowerCase() : x)),
      [l1Token.toLowerCase(), token.toLowerCase(), assetType, native ? 18 : 6, i + 1, 3],
    );
  }
  if (action === "asset-prepare-l1") {
    if (!native) {
      save("asset-registration.json", { l1Token, l2Token: token, versions: commitments });
    }
    const { height, id } = await accepted("asset-bootstrap");
    for (const c of commitments) {
      const receipt = await sendL1(
        owners.dispatcherOwner,
        "L1BridgeDispatcher",
        cfg.l1Dispatcher,
        "prepareAssetReceiving",
        [c, height, id],
      );
      save("asset-prepared.json", { block: receipt.blockHash });
    }
  } else if (action === "asset-activate-l2") {
    const { height, id, record } = await accepted("asset-bootstrap");
    const slots = acceptedSlots(height);
    const [, stage] = await read(l2, "L2Outbox", a.L2Outbox, "bootstrap");
    if (stage === 0) {
      const p = await opening(
        l1,
        route.address,
        [...slots.config, ...slots.record],
        origin.blockHash,
      );
      await sign(
        3,
        a.L2Outbox,
        calldata("L2Outbox", "proveBootstrap", [originID, id, record, bootstrap(p, height)]),
      );
    }
    if (mixed)
      await sign(
        3,
        a.L2BridgeDispatcher,
        calldata("L2BridgeDispatcher", "prepareGenericReceiving", []),
      );
    for (const c of commitments) {
      const key = routeSlot(outbound, c);
      const d = await opening(l1, cfg.l1Dispatcher, [key], origin.blockHash);
      await sign(
        3,
        a.L2Outbox,
        calldata("L2Outbox", "enableAssetSending", [c, originID, single(d, key, 1n)]),
      );
      await sign(
        3,
        a.L2BridgeDispatcher,
        calldata("L2BridgeDispatcher", "prepareAssetReceiving", [c, c]),
      );
    }
  } else if (action === "asset-send-l1" || action === "asset-enable-l1") {
    const { height, id, record } = await accepted("asset-enabled");
    const prepared = async (key) =>
      single(
        await opening(l2, a.L2BridgeDispatcher, [key], record.postAnchor.executionBlockHash),
        key,
        1n,
      );
    for (const c of commitments) {
      await sendL1(owners.outboxOwner, "L1BridgeHub", cfg.l1Hub, "enableAssetSending", [
        c,
        height,
        id,
        await prepared(routeSlot(source, c)),
      ]);
    }
    if (mixed)
      await sendL1(owners.outboxOwner, "L1BridgeHub", cfg.l1Hub, "enableGenericSending", [
        height,
        id,
        await prepared(readySlot(source)),
      ]);
    if (action === "asset-enable-l1") return;
    const before = await readL1Token(address);
    const initialEscrow = await readL1Token(cfg.l1Escrow);
    const initialVault = await l1.getBalance({ address: cfg.l1Vault });
    const initialReserve = await l2.getBalance({ address: a.L2NativeReserve });
    const initialRecipient = await readL2Token(metis ? l2Recipient : m.LiquidRecipient);
    const initialL1Recipient = await readL1Token(l1Recipient),
      initialL1Refund = await readL1Token(l1Refund);
    const initialL2Refund = await readL2Token(l2Refund);
    const initialSupply = metis ? 0n : await read(l2, "BridgedERC20", token, "totalSupply");
    if (!eth)
      await txL1({
        to: l1Token,
        data: calldata("DevelopmentERC20", "approve", [cfg.l1Escrow, delivered + pending]),
      });
    let fees = 0n,
      genericFee = 0n,
      probeFee = 0n,
      waitingFee = 0n;
    const initialRates = await events(l1, "L1BridgeHub", cfg.l1Hub, "FeesChanged");
    assert.equal(initialRates.length, 1);
    assert.equal(initialRates[0].args.assetFee, 50000n);
    const prices = [{ ...initialRates[0].args, transactionHash: initialRates[0].transactionHash }],
      sends = [];
    for (const amount of [delivered, pending]) {
      if (!native && amount === pending) prices.push(await changeAssetFee(60000n));
      const tx = cli(
        "prepare-send",
        "e2m",
        "asset",
        asset,
        address,
        String(amount),
        metis ? l2Recipient : m.LiquidRecipient,
        native ? l1Refund : address,
      );
      const sent = await txL1(tx);
      const [append] = parseEventLogs({
        abi: abi("L1BridgeHub"),
        eventName: "MessageAppended",
        logs: sent.logs,
        strict: true,
      });
      const msg = parsed(append.args, "e2m");
      assert.equal(msg.asset.mappingCommitment, asset);
      assert.equal(msg.asset.amount, amount);
      assert.equal(msg.feeVersion, prices.at(-1).version);
      assert.equal(msg.feeAmount, !native && amount === pending ? 60000n : 50000n);
      assert.equal(BigInt(tx.value), msg.feeAmount + (eth ? amount : 0n));
      sends.push({
        hash: sent.transactionHash,
        messageID: msg.messageID,
        envelope: msg.envelope,
        feeAmount: msg.feeAmount,
        feeVersion: msg.feeVersion,
      });
      fees += msg.feeAmount;
      if (mixed && amount === delivered) {
        const generic = cli(
          "prepare-send",
          "e2m",
          a.L1Origin,
          calldata("L1Origin", "latest", []),
          String(m.GenericBridge.MaxTargetGas),
        );
        await txL1(generic);
        genericFee = BigInt(generic.value);
        assert.equal(await l2.getCode({ address: worker }), undefined);
        const wait = cli("prepare-send", "e2m", worker, "0x", String(m.GenericBridge.MaxTargetGas));
        await txL1(wait);
        waitingFee = BigInt(wait.value);
        const probe = cli(
          "prepare-send",
          "e2m",
          a.L1Origin,
          calldata("L1Origin", "latest", []),
          String(m.GenericBridge.MaxTargetGas),
        );
        await txL1(probe);
        probeFee = BigInt(probe.value);
        fees += genericFee + probeFee + waitingFee;
      }
    }
    if (!native) {
      prices.push(await changeAssetFee(70000n));
      assert.equal(fees, 110000n);
    }
    const closed = await sendL1(owners.outboxOwner, "L1BridgeHub", cfg.l1Hub, "closeAssetSending", [
      asset,
      zeroHash,
    ]);
    assert.equal(await readL1Token(cfg.l1Escrow), initialEscrow + delivered + pending);
    if (!eth) assert.equal(await readL1Token(address), before - delivered - pending);
    assert.equal(await l1.getBalance({ address: cfg.l1Vault }), initialVault + fees);
    if (metis) {
      // Keep the second deposit outstanding across the first solvency checkpoint.
      const pendingID = (await events(l1, "L1BridgeHub", cfg.l1Hub, "MessageAppended")).at(-1).args
        .messageId;
      await sign(
        3,
        a.L2BridgeDispatcher,
        calldata("L2BridgeDispatcher", "setMessageDisabled", [pendingID, true]),
      );
    }
    save("asset-locked.json", {
      block: closed.blockHash,
      prices,
      sends,
      before,
      fees,
      genericFee,
      probeFee,
      waitingFee,
      initialEscrow,
      initialVault,
      initialReserve,
      initialRecipient,
      initialL1Recipient,
      initialL1Refund,
      initialL2Refund,
      initialSupply,
    });
  } else if (action === "asset-burn") {
    const baseline = load(file("asset-locked.json"));
    if (mixed) {
      const [assetResult, genericResult, probeResult] = load(file("executor-range-delivery.json"));
      assert.equal(assetResult.Transaction, genericResult.Transaction);
      assert.equal(assetResult.Transaction, probeResult.Transaction);
      const tx = await l2.getTransaction({ hash: assetResult.Transaction });
      assert.equal(tx.from.toLowerCase(), worker.toLowerCase());
      const sourceLogs = await events(l1, "L1BridgeHub", cfg.l1Hub, "MessageAppended");
      assert.equal(sourceLogs.length, 5);
      for (const [position, result, outcome] of [
        [0, assetResult, 1],
        [1, genericResult, 1],
        [3, probeResult, 1],
      ]) {
        assert.equal(sourceLogs[position].args.messageId, result.Message);
        assert.equal(result.Status, outcome);
      }
      assert.deepEqual(
        [assetResult, genericResult, probeResult].map((x) => x.Attributed),
        [0, 1, 1],
      );
      const [status] = await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "result", [
        sourceLogs[2].args.messageId,
      ]);
      assert.equal(status, 0);
      const executions = await events(
        l2,
        "L2BridgeDispatcher",
        a.L2BridgeDispatcher,
        "MessageExecuted",
      );
      const publicTx = await l2.getTransaction({ hash: executions[0].transactionHash });
      assert.equal(publicTx.from.toLowerCase(), m.LiquidRecipient.toLowerCase());
      assert.deepEqual(
        executions.map((event) => [event.args.messageId, event.transactionHash]),
        [
          [assetResult.Message, publicTx.hash],
          [genericResult.Message, tx.hash],
          [probeResult.Message, tx.hash],
        ],
      );
      save("mixed-delivery.json", {
        publicDelivery: {
          transaction: publicTx.hash,
          sender: publicTx.from,
          message: assetResult.Message,
        },
        workerBatch: {
          transaction: tx.hash,
          sender: tx.from,
          asset: assetResult,
          generic: genericResult,
          probe: probeResult,
        },
        waiting: sourceLogs[2].args.messageId,
      });
    }
    assert.equal(
      await readL2Token(metis ? l2Recipient : m.LiquidRecipient),
      BigInt(baseline.initialRecipient) + delivered,
    );
    if (metis)
      assert.equal(
        await l2.getBalance({ address: a.L2NativeReserve }),
        BigInt(baseline.initialReserve) - delivered,
      );
    else {
      assert.equal(
        await read(l2, "BridgedERC20", token, "totalSupply"),
        BigInt(baseline.initialSupply) + delivered,
      );
      await sign(
        3,
        token,
        calldata("BridgedERC20", "approve", [a.L2Outbox, returned + pendingReturn]),
      );
    }
    for (const amount of [native ? returned : returned - 1n, pendingReturn]) {
      const tx = cli(
        "prepare-send",
        "m2e",
        "asset",
        asset,
        m.LiquidRecipient,
        String(amount),
        native ? l1Recipient : address,
        l2Refund,
      );
      await sign(3, tx.to, tx.data, BigInt(tx.value));
    }
    await sign(3, a.L2Outbox, calldata("L2Outbox", "closeAssetSending", [asset, successor]));
  } else if (action === "asset-burn-v2") {
    assert.equal(m.GenericBridge.EpochCapacity, 2);
    const tx = cli(
      "prepare-send",
      "m2e",
      "asset",
      successor,
      m.LiquidRecipient,
      "1",
      address,
      m.LiquidRecipient,
    );
    await sign(3, tx.to, tx.data, BigInt(tx.value));
  } else if (action === "asset-retire") {
    if (metis) {
      // The pending withdrawal remains a liability until its proven retirement is refunded.
      const pendingID = (await events(l2, "L2Outbox", a.L2Outbox, "MessageAppended")).at(-1).args
        .messageId;
      await sendL1(
        owners.dispatcherOwner,
        "L1BridgeDispatcher",
        cfg.l1Dispatcher,
        "setMessageDisabled",
        [pendingID, true],
      );
    }
    const cutoff = mixed ? 5n : 2n;
    const key = routeSlot(source, asset);
    const p = await opening(l1, cfg.l1Hub, [key], origin.blockHash);
    await sign(
      3,
      a.L2BridgeDispatcher,
      calldata("L2BridgeDispatcher", "retireAssetReceiving", [
        asset,
        originID,
        single(p, key, 2n | (cutoff << 8n)),
      ]),
    );
    await sign(3, a.L2BridgeDispatcher, calldata("L2BridgeDispatcher", "pauseDelivery", [true]));
    await sign(3, retirementWorker, "0x", 25000000000000000n);
  } else if (action === "asset-release") {
    const checkpoint = await accepted("asset-return");
    const { height, id, record } = checkpoint;
    const releasedRoots = [];
    for (const epoch of native ? [0] : [0, 1])
      releasedRoots.push(await releaseEpoch(epoch, checkpoint));
    const cancellations = await events(
      l2,
      "L2BridgeDispatcher",
      a.L2BridgeDispatcher,
      "AssetCancelled",
    );
    assert.equal(cancellations.length, 1);
    const [
      {
        args: { messageId: cancelled, reason, cutoff },
      },
    ] = cancellations;
    assert.equal(reason, 3);
    assert.equal(cutoff, mixed ? 5n : 2n);
    const msgs = await events(l1, "L1BridgeHub", cfg.l1Hub, "MessageAppended");
    const msg = msgs.find((log) => log.args.messageId === cancelled);
    const transfer = parsed(msg.args, "e2m");
    assert.equal(transfer.sourceNonce, mixed ? 4n : 1n);
    const original = load(file("asset-locked.json")).sends[1];
    assert.equal(transfer.envelope, original.envelope);
    assert.equal(msg.args.messageId, original.messageID);
    if (!native) save("asset-retired-weight.json", await changeAssetFee(80000n));
    const refund = cli("prepare-refund", "e2m", cancelled, String(height), id, refundIndex());
    assert.equal(refund.status, "eligible");
    assert.equal(refund.recipient.toLowerCase(), transfer.asset.refundRecipient.toLowerCase());
    const principal = async () => ({
      balance: await readL1Token(refund.recipient),
      locked: await read(l1, "L1BridgeEscrow", cfg.l1Escrow, "lockedERC20", [l1Token]),
    });
    const before = native ? undefined : await principal();
    if (existsSync(file("browser-refunds"))) {
      const payment = browserRefund("e2m", msg.transactionHash, cancelled);
      assert.equal((await l1.waitForTransactionReceipt({ hash: payment.hash })).status, "success");
    } else await txL1(refund);
    assert.equal(cli("prepare-refund", "e2m", cancelled, String(height), id).status, "paid");
    assert.equal(await read(l1, "L1BridgeHub", cfg.l1Hub, "debit", [cancelled]), 2);
    if (before) {
      const after = await principal();
      assert.equal(after.balance - before.balance, pending);
      assert.equal(before.locked - after.locked, pending);
      save("refund-ethereum.json", {
        sourceTransaction: msg.transactionHash,
        id: cancelled,
        recipient: refund.recipient,
        before,
        after,
      });
    }
    const baseline = load(file("asset-locked.json"));
    const outstanding = delivered - returned;
    const fees = BigInt(baseline.fees);
    const expectedBacking = BigInt(baseline.initialEscrow) + outstanding;
    assert.equal(await readL1Token(cfg.l1Escrow), expectedBacking);
    assert.equal(
      await read(l1, "L1BridgeEscrow", cfg.l1Escrow, "lockedPrincipal", [l1Token]),
      expectedBacking,
    );
    // Only ordinary ERC20s have an opening ledger. ETH and designated METIS
    // use the real balance at their fixed funding address.
    assert.equal(
      await read(l1, "L1BridgeEscrow", cfg.l1Escrow, "lockedERC20", [l1Token]),
      native ? 0n : expectedBacking,
    );
    assert.equal(
      await l1.getBalance({ address: cfg.l1Vault }),
      BigInt(baseline.initialVault) + fees,
    );
    if (native) {
      assert.equal(await readL1Token(l1Recipient), BigInt(baseline.initialL1Recipient) + returned);
      assert.equal(await readL1Token(l1Refund), BigInt(baseline.initialL1Refund) + pending);
    } else {
      assert.equal(await readL1Token(address), BigInt(baseline.before) - outstanding);
      assert.equal(
        await read(l2, "BridgedERC20", token, "totalSupply"),
        outstanding - pendingReturn,
      );
    }
    const key = routeSlot(outbound, asset);
    const p = await opening(l2, a.L2Outbox, [key], record.postAnchor.executionBlockHash);
    await sendL1(
      owners.dispatcherOwner,
      "L1BridgeDispatcher",
      cfg.l1Dispatcher,
      "retireAssetReceiving",
      [asset, height, id, single(p, key, 0x202n)],
    );
    const tx = cli("prepare-execution", "m2e", "1", String(height), id);
    const terminal = await txL1(tx);
    const replay = await txL1(tx);
    assert.equal(replay.logs.length, 0);
    save("asset-l1-terminal.json", {
      block: terminal.blockHash,
      transaction: terminal.transactionHash,
      replay: replay.transactionHash,
    });
    save("asset-result.json", {
      kind,
      acceptedID: id,
      delivered,
      returned,
      refunded: pending,
      outstanding,
      fees,
      releasedRoots,
      refundedMessage: cancelled,
    });
  } else if (action === "asset-refund-l2") {
    const cancellations = await events(
      l1,
      "L1BridgeDispatcher",
      cfg.l1Dispatcher,
      "AssetCancelled",
    );
    assert.equal(cancellations.length, 1);
    const [
      {
        args: { messageId: cancelled, reason, cutoff },
      },
    ] = cancellations;
    assert.equal(reason, 3);
    assert.equal(cutoff, 2n);
    const msgs = await events(l2, "L2Outbox", a.L2Outbox, "MessageAppended");
    const msg = msgs.find((log) => log.args.messageId === cancelled);
    const transfer = parsed(msg.args, "m2e");
    assert.equal(transfer.sourceNonce, 1n);
    const refund = cli("prepare-refund", "m2e", cancelled, originID, refundIndex());
    assert.equal(refund.status, "eligible");
    assert.equal(refund.recipient.toLowerCase(), transfer.asset.refundRecipient.toLowerCase());
    assert.equal(refund.recipient.toLowerCase(), l2Refund.toLowerCase());
    const beforeRefund = native
      ? undefined
      : {
          balance: await readL2Token(l2Refund),
          supply: await read(l2, "BridgedERC20", token, "totalSupply"),
        };
    if (existsSync(file("browser-refunds"))) {
      const payment = browserRefund("m2e", msg.transactionHash, cancelled);
      const raw = await l2.request({
        method: "eth_getRawTransactionByHash",
        params: [payment.hash],
      });
      assert(raw && keccak256(raw) === payment.hash);
      signed.push(raw);
    } else await sign(3, refund.to, refund.data);
    const executions = await events(
      l2,
      "L2BridgeDispatcher",
      a.L2BridgeDispatcher,
      "MessageExecuted",
    );
    const retired = await events(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "AssetCancelled");
    assert.equal(executions.length, mixed ? 3 : 1);
    assert.equal(retired.length, 1);
    const workers = await Promise.all(
      [executions.at(-1), retired[0]].map(({ transactionHash }) =>
        l2.getTransaction({ hash: transactionHash }),
      ),
    );
    assert.equal(workers[0].from.toLowerCase(), worker.toLowerCase());
    assert.equal(workers[1].from.toLowerCase(), retirementWorker.toLowerCase());
    save("asset-refund-l2.json", {
      sourceTransaction: msg.transactionHash,
      recipient: refund.recipient,
      beforeRefund,
      messageID: cancelled,
      originID,
      originBlock: origin.blockNumber,
    });
  } else if (action === "asset-audit") {
    const { id } = await accepted("asset-refunded");
    const { messageID, beforeRefund, sourceTransaction, recipient } = load(
      file("asset-refund-l2.json"),
    );
    const base = load(file("asset-locked.json"));
    assert.equal(await read(l2, "L2Outbox", a.L2Outbox, "debit", [messageID]), 2);
    const balance = await readL2Token(l2Refund);
    assert.equal(balance, BigInt(base.initialL2Refund) + pendingReturn);
    const outstanding = delivered - returned;
    if (metis) {
      assert.equal(
        await l2.getBalance({ address: a.L2NativeReserve }),
        BigInt(base.initialReserve) - outstanding,
      );
    } else {
      const supply = await read(l2, "BridgedERC20", token, "totalSupply");
      assert.equal(supply, BigInt(base.initialSupply) + outstanding);
      if (!native) {
        assert.equal(balance - BigInt(beforeRefund.balance), pendingReturn);
        assert.equal(supply - BigInt(beforeRefund.supply), pendingReturn);
        save("refund-metis.json", {
          sourceTransaction,
          id: messageID,
          recipient,
          before: beforeRefund,
          after: { balance, supply },
        });
      }
    }
    const sealedRoots = [];
    if (native) assert.equal(m.GenericBridge.EpochCapacity, 1);
    for (const [src, dst, outbox, dispatcher, domain, instance, srcABI, dstABI] of native
      ? [
          [
            l1,
            l2,
            cfg.l1Hub,
            a.L2BridgeDispatcher,
            source,
            cfg.outboxInstances.e2m,
            "L1BridgeHub",
            "L2BridgeDispatcher",
          ],
          [
            l2,
            l1,
            a.L2Outbox,
            cfg.l1Dispatcher,
            outbound,
            cfg.outboxInstances.m2e,
            "L2Outbox",
            "L1BridgeDispatcher",
          ],
        ]
      : []) {
      const root = await read(src, srcABI, outbox, "sealedRoot", [0n]);
      const identity = bridgeRootIdentityID({
        sourceDomain: domain,
        bridgeVersion: instance.bridgeVersion,
        epochCapacity: 1n,
        epoch: 0n,
        epochStartNonce: 0n,
        epochCount: 1n,
        rootGlobalCount: 1n,
        root,
      });
      const certified = await read(dst, dstABI, dispatcher, "authenticatedRoots", [1n, root]);
      assert.notEqual(certified, zeroHash);
      sealedRoots.push({ domain, root, identity });
    }
    save("asset-result.json", {
      ...load(file("asset-result.json")),
      acceptedID: id,
      sealedRoots,
      restored: pendingReturn,
      restoredMessage: messageID,
    });
  } else throw Error("unknown asset step " + action);
}
