// Source and target transactions for a fresh, independently registered asset mapping.
import { existsSync } from "node:fs";
import { execFileSync } from "node:child_process";
import assert from "node:assert/strict";
import {
  encodeAbiParameters,
  encodeDeployData,
  decodeFunctionData,
  getContractAddress,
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
import { parseWalletMessage } from "@metisl2/sdk/wallet";
import { standardTokenDeployment } from "./standard-token.mjs";
import { acceptedSlots } from "../da/accepted-layout.mjs";

const tag = (name) => keccak256(stringToHex("METIS_" + name + "_V1"));
const digest = (types, args) => keccak256(encodeAbiParameters(parseAbiParameters(types), args));
const assetSlot = (name, domain, asset, version = 1) =>
  digest("bytes32,bytes32,bytes32,uint32", [tag(name), domain, asset, version]);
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
  wallet,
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
  entry,
  cli,
  abi,
}) {
  const retirementWorker = privateKeyToAccount(toHex(11, { size: 32 })).address;
  const address = wallet.account.address;
  const sendL1 = (name, to, method, args) => txL1({ to, data: calldata(name, method, args) });
  const kind = process.env.METIS_BRIDGE_ASSET ?? "asset";
  assert(["asset", "eth", "metis"].includes(kind));
  const eth = kind === "eth",
    metis = kind === "metis",
    native = eth || metis;
  const mixed = process.env.METIS_BRIDGE_MIXED === "1";
  const versions = [1, 2];
  const assetType = eth ? 2 : metis ? 3 : 1;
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
  const asset = digest("bytes32,bytes32,uint8,address", [
    tag("ASSET_ID"),
    route.genesisHash,
    assetType,
    l1Token,
  ]);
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
    const { id: instance, domain } = cfg.outboxInstances.m2e;
    const release = load(file("static-execute-" + epoch + ".json"));
    const {
      args: [identity, proof],
    } = decodeFunctionData({ abi: abi("L1BridgeDispatcher"), data: release.data });
    assert.equal(proof.height, height);
    assert.equal(proof.acceptedID, id);
    // Epoch 0 is sealed. The DUSD successor mapping uses the current checkpoint.
    for (const nodes of [proof.outboxAccount, proof.tree.count, proof.tree.root])
      assert.equal(nodes.length > 0, epoch === 0);
    assert.equal(identity.epoch, BigInt(epoch));
    assert.equal(identity.rootGlobalCount, native ? 1n : BigInt(2 + epoch));
    if (epoch === 0)
      assert.equal(
        identity.root,
        await read(l2, "L2Outbox", a.L2Outbox, "sealedRoot", [domain, 0n]),
      );
    else assert.equal(identity.root, record.postAnchor.outbox.root);
    assert.equal(identity.sourceDomain, domain);
    assert.equal(identity.outboxInstanceId, instance);
    await txL1(release);
    await txL1(release);
    const rootID = bridgeRootIdentityID(identity);
    const [authenticated] = await read(
      l1,
      "L1BridgeDispatcher",
      cfg.l1Dispatcher,
      "authenticatedRoots",
      [rootID],
    );
    assert(authenticated);
    return { instance, domain, epoch, rootID, count: identity.rootGlobalCount };
  }
  if (action === "asset-deploy") {
    const nonce = await l2.getTransactionCount({ address: m.LiquidRecipient });
    const adapter = getContractAddress({ from: m.LiquidRecipient, nonce: BigInt(nonce) });
    const artifact = load("contracts/out/AssetMappingRegistry.sol/ERC20Adapter.json");
    await sign(
      3,
      undefined,
      encodeDeployData({
        abi: artifact.abi,
        bytecode: artifact.bytecode.object,
        args: [a.L2AssetAdapterRegistry],
      }),
    );
    let token = eth ? a.L2ETH : a.L2NativeReserve;
    if (!native) {
      const deployment = standardTokenDeployment(
        asset,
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
    save("asset-addresses.json", { adapter, token });
    return;
  }
  const addresses = load(file("asset-addresses.json"));
  const adapter = addresses.adapter,
    token = eth ? a.L2ETH : metis ? a.L2NativeReserve : addresses.token;
  const readL2Token = (who) =>
    metis
      ? l2.getBalance({ address: who, blockTag: "latest" })
      : read(l2, "BridgedERC20", token, "balanceOf", [who]);
  const source = await read(l1, "L1BridgeHub", cfg.l1Hub, "sourceDomain");
  const outbound = await read(l2, "L2Outbox", a.L2Outbox, "sourceDomain");
  assert.equal(source, await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "sourceDomain"));
  assert.equal(outbound, cfg.outboxInstances.m2e.domain);
  const weight = async (units) => {
    const before = await read(l1, "L1BridgeHub", cfg.l1Hub, "feeVersion");
    const receipt = await sendL1("L1BridgeHub", cfg.l1Hub, "setFees", [1n, 1n, 1n, units]);
    const logs = parseEventLogs({
      abi: abi("L1BridgeHub"),
      eventName: "FeeConfigUpdated",
      strict: true,
      logs: receipt.logs,
    });
    assert.equal(logs.length, 1);
    const { args, transactionHash } = logs[0];
    assert.equal(args.version, before + 1n);
    assert.equal(args.sourceDomain, source);
    assert.deepEqual(
      [args.baseFee, args.bytePrice, args.gasPrice, args.assetServiceGasUnits],
      [1n, 1n, 1n, units],
    );
    const at = (functionName, args = []) =>
      l1.readContract({
        address: cfg.l1Hub,
        abi: abi("L1BridgeHub"),
        functionName,
        args,
        blockNumber: receipt.blockNumber,
      });
    assert.equal(await at("assetServiceGasUnits"), units);
    assert.equal(await at("feeVersion"), args.version);
    return { ...args, transactionHash };
  };
  if (action === "asset-register") {
    const code = async (client, address) => keccak256(await client.getCode({ address }));
    const mapping = {
      l1Network: route.genesisHash,
      l2Network: m.Instance,
      assetId: asset,
      version: 1,
      assetType,
      representationKind: eth ? 3 : metis ? 4 : 1,
      l1Token,
      l2Token: token,
      l1Adapter: cfg.l1Adapter,
      l2Adapter: adapter,
      l1TokenCode: eth ? zeroHash : await code(l1, l1Token),
      l2TokenCode: await code(l2, token),
      l1AdapterCode: await code(l1, cfg.l1Adapter),
      l2AdapterCode: await code(l2, adapter),
      decimals: native ? 18 : 6,
      directions: 3,
      l1Escrow: cfg.l1Escrow,
    };
    for (const version of versions) {
      mapping.version = version;
      if (!native) {
        for (const [client, registry, account] of [
          [l1, cfg.l1Registry, address],
          [l2, a.L2AssetAdapterRegistry, m.LiquidRecipient],
        ]) {
          // A resumed ceremony may already have mined this registration on Ethereum.
          // txL1 will verify the receipt for its journaled transaction.
          if (
            client === l1 &&
            process.env.METIS_BRIDGE_CEREMONY &&
            (await read(l1, "AssetMappingRegistry", registry, "latestVersion", [asset])) >= version
          )
            continue;
          await client.simulateContract({
            address: registry,
            account,
            abi: abi("AssetMappingRegistry"),
            functionName: "register",
            args: [mapping],
          });
        }
      }
      await sendL1("AssetMappingRegistry", cfg.l1Registry, "register", [mapping]);
      await sign(
        3,
        a.L2AssetAdapterRegistry,
        calldata("AssetMappingRegistry", "register", [mapping]),
      );
    }
    return;
  }
  const left = await read(l1, "AssetMappingRegistry", cfg.l1Registry, "route", [asset, 1]);
  const right = await read(l2, "AssetMappingRegistry", a.L2AssetAdapterRegistry, "route", [
    asset,
    1,
  ]);
  assert.equal(left.commitment, right.commitment);
  if (action === "asset-prepare-l1") {
    if (!native) {
      assert.equal(
        await read(l2, "AssetMappingRegistry", a.L2AssetAdapterRegistry, "standardRepresentation", [
          asset,
        ]),
        token,
      );
      const l1v2 = await read(l1, "AssetMappingRegistry", cfg.l1Registry, "route", [asset, 2]);
      const l2v2 = await read(l2, "AssetMappingRegistry", a.L2AssetAdapterRegistry, "route", [
        asset,
        2,
      ]);
      assert.equal(l1v2.commitment, l2v2.commitment);
      assert.notEqual(l1v2.commitment, left.commitment);
      save("asset-registration.json", {
        asset,
        l1Token,
        l2Token: token,
        versions: [left.commitment, l1v2.commitment],
      });
    }
    const { height, id } = await accepted("asset-bootstrap");
    for (const version of versions) {
      const receipt = await sendL1("L1BridgeDispatcher", cfg.l1Dispatcher, "prepareAsset", [
        outbound,
        asset,
        version,
        height,
        id,
      ]);
      save("asset-prepared.json", { block: receipt.blockHash });
    }
  } else if (action === "asset-activate-l2") {
    const { height, id, record } = await accepted("asset-bootstrap");
    const slots = acceptedSlots(height);
    for (const version of versions) {
      const key = assetSlot("ASSET_RECEIVE_PREPARED", outbound, asset, version);
      const [p, d] = await Promise.all([
        opening(l1, route.address, [...slots.config, ...slots.record], origin.blockHash),
        opening(l1, cfg.l1Dispatcher, [key], origin.blockHash),
      ]);
      assert.equal(
        BigInt(entry(d, key).value),
        BigInt(
          (
            await read(l2, "AssetMappingRegistry", a.L2AssetAdapterRegistry, "route", [
              asset,
              version,
            ])
          ).commitment,
        ),
      );
      const proof = {
        account: p.accountProof,
        config: slots.config.map((k) => entry(p, k).proof),
        record: slots.record.map((k) => entry(p, k).proof),
      };
      const boot = [asset, version, originID, id, record, proof];
      if (mixed && version === 1)
        await sign(
          3,
          a.L2BridgeDispatcher,
          calldata("L2BridgeDispatcher", "enableReceiving", [source, originID, id, record, proof]),
        );
      await sign(
        3,
        a.L2BridgeDispatcher,
        calldata("L2BridgeDispatcher", "prepareAsset", [source, ...boot]),
      );
      await sign(
        3,
        a.L2Outbox,
        calldata("L2Outbox", "enableAssetSending", [
          outbound,
          ...boot,
          { account: d.accountProof, prepared: entry(d, key).proof },
        ]),
      );
    }
  } else if (action === "asset-send-l1" || action === "asset-enable-l1") {
    const { height, id, record } = await accepted("asset-enabled");
    const units = await read(l1, "L1BridgeHub", cfg.l1Hub, "assetServiceGasUnits");
    const globalVersion = await read(l1, "L1BridgeHub", cfg.l1Hub, "feeVersion");
    for (const version of versions) {
      const [quotedDomain, commitment, fee] = await read(
        l1,
        "L1BridgeHub",
        cfg.l1Hub,
        "quoteAssetFee",
        [asset, version],
      );
      assert.equal(quotedDomain, source);
      assert.equal(fee.feeVersion, globalVersion);
      assert.equal(fee.serviceGasUnits, units);
      assert.equal(
        commitment,
        (
          await read(l2, "AssetMappingRegistry", a.L2AssetAdapterRegistry, "route", [
            asset,
            version,
          ])
        ).commitment,
      );
      const key = assetSlot("ASSET_RECEIVE_PREPARED", source, asset, version);
      const p = await opening(
        l2,
        a.L2BridgeDispatcher,
        [key],
        record.postAnchor.executionBlockHash,
      );
      assert.equal(
        BigInt(entry(p, key).value),
        BigInt(
          (await read(l1, "AssetMappingRegistry", cfg.l1Registry, "route", [asset, version]))
            .commitment,
        ),
      );
      await sendL1("L1BridgeHub", cfg.l1Hub, "enableAssetSending", [
        source,
        asset,
        version,
        height,
        id,
        p.accountProof,
        entry(p, key).proof,
      ]);
    }
    if (mixed) {
      const key = readySlot(source);
      const p = await opening(
        l2,
        a.L2BridgeDispatcher,
        [key],
        record.postAnchor.executionBlockHash,
      );
      assert.equal(BigInt(entry(p, key).value), 1n);
      await sendL1("L1BridgeHub", cfg.l1Hub, "enableSending", [
        source,
        height,
        id,
        p.accountProof,
        entry(p, key).proof,
      ]);
    }
    if (action === "asset-enable-l1") return;
    const before = await readL1Token(address);
    const initialEscrow = await readL1Token(cfg.l1Escrow);
    const initialReserve = await l2.getBalance({ address: a.L2NativeReserve });
    const initialRecipient = await readL2Token(metis ? l2Recipient : m.LiquidRecipient);
    const initialL1Recipient = await readL1Token(l1Recipient),
      initialL1Refund = await readL1Token(l1Refund);
    const initialL2Refund = await readL2Token(l2Refund);
    const initialSupply = metis ? 0n : await read(l2, "BridgedERC20", token, "totalSupply");
    if (!eth)
      await sendL1("DevelopmentERC20", l1Token, "approve", [cfg.l1Escrow, delivered + pending]);
    let fees = 0n,
      genericFee = 0n,
      failedFee = 0n,
      waitingFee = 0n;
    const initialRates = await events(l1, "L1BridgeHub", cfg.l1Hub, "FeeConfigUpdated");
    assert.equal(initialRates.length, 1);
    assert.equal(initialRates[0].args.assetServiceGasUnits, 50000n);
    const prices = [{ ...initialRates[0].args, transactionHash: initialRates[0].transactionHash }],
      sends = [];
    for (const amount of [delivered, pending]) {
      if (!native && amount === pending) prices.push(await weight(60000n));
      const tx = cli(
        "prepare-send",
        "e2m",
        "asset",
        asset,
        "1",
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
      const msg = parseWalletMessage(append.args.envelope, { direction: "e2m", domain: source });
      const expectedUnits = !native && amount === pending ? 60000n : 50000n;
      assert.equal(msg.asset.mappingVersion, 1);
      assert.equal(msg.asset.amount, amount);
      assert.equal(msg.messageID, append.args.messageID);
      assert.equal(msg.fee.serviceGasUnits, expectedUnits);
      assert.equal(msg.fee.canonicalMessageBytes, 544n);
      assert.equal(msg.fee.feeVersion, prices.at(-1).version);
      assert.equal(msg.fee.amountWei, expectedUnits + 545n);
      assert.equal(BigInt(tx.value), msg.fee.amountWei + (eth ? amount : 0n));
      sends.push({
        hash: sent.transactionHash,
        messageID: msg.messageID,
        envelope: msg.envelope,
        fee: msg.fee,
      });
      fees += msg.fee.amountWei;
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
        const failed = cli(
          "prepare-send",
          "e2m",
          a.L1Origin,
          "0xffffffff",
          String(m.GenericBridge.MaxTargetGas),
        );
        await txL1(failed);
        failedFee = BigInt(failed.value);
        fees += genericFee + failedFee + waitingFee;
      }
    }
    if (!native) {
      prices.push(await weight(70000n));
      assert.equal(fees, 111090n);
      assert.equal(
        (await read(l1, "AssetMappingRegistry", cfg.l1Registry, "route", [asset, 1])).commitment,
        left.commitment,
      );
    }
    const closed = await sendL1("L1BridgeHub", cfg.l1Hub, "closeAssetSending", [
      source,
      asset,
      1,
      native ? 2 : 0,
    ]);
    assert.equal(
      await readL1Token(cfg.l1Escrow),
      initialEscrow + delivered + pending + (eth ? fees : 0n),
    );
    if (!eth) assert.equal(await readL1Token(address), before - delivered - pending);
    assert.equal(await read(l1, "L1BridgeEscrow", cfg.l1Escrow, "totalLockedFeeWei"), fees);
    if (metis) {
      // Keep the second deposit outstanding across the first solvency checkpoint.
      const pendingID = (await events(l1, "L1BridgeHub", cfg.l1Hub, "MessageAppended")).at(-1).args
        .messageID;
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
      failedFee,
      waitingFee,
      initialEscrow,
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
      const [assetResult, genericResult, failedResult] = load(file("executor-range-delivery.json"));
      assert.equal(assetResult.Transaction, genericResult.Transaction);
      assert.equal(assetResult.Transaction, failedResult.Transaction);
      const tx = await l2.getTransaction({ hash: assetResult.Transaction });
      assert.equal(tx.from.toLowerCase(), worker.toLowerCase());
      const sourceLogs = await events(l1, "L1BridgeHub", cfg.l1Hub, "MessageAppended");
      assert.equal(sourceLogs.length, 5);
      for (const [position, result, outcome] of [
        [0, assetResult, 1],
        [1, genericResult, 1],
        [3, failedResult, 2],
      ]) {
        assert.equal(sourceLogs[position].args.messageID, result.Message);
        assert.equal(result.Status, outcome);
      }
      assert.equal(BigInt(genericResult.EarnedWei), BigInt(baseline.genericFee));
      assert.equal(
        await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "messageStatus", [
          sourceLogs[2].args.messageID,
        ]),
        0,
      );
      assert.equal(BigInt(failedResult.EarnedWei), BigInt(baseline.failedFee));
      assert.equal(BigInt(assetResult.EarnedWei), 0n);
      const assetFee = parseWalletMessage(sourceLogs[0].args.envelope, {
        direction: "e2m",
        domain: source,
      }).fee.amountWei;
      const workerFee = BigInt(genericResult.EarnedWei) + BigInt(failedResult.EarnedWei);
      const amount = assetFee + workerFee;
      const accruals = await events(l2, "L2FeeLedger", a.L2FeeLedger, "ExecutorFeeAccrued");
      assert.equal(accruals.length, 2);
      const publicTx = await l2.getTransaction({ hash: accruals[0].transactionHash });
      assert.equal(publicTx.from.toLowerCase(), m.LiquidRecipient.toLowerCase());
      assert.equal(accruals[0].args.amountWei, assetFee);
      assert.equal(accruals[1].transactionHash, tx.hash);
      assert.equal(accruals[1].args.amountWei, workerFee);
      const executions = await events(
        l2,
        "L2BridgeDispatcher",
        a.L2BridgeDispatcher,
        "MessageExecuted",
      );
      assert.deepEqual(
        executions.map((event) => [event.args.messageID, event.transactionHash]),
        [
          [assetResult.Message, publicTx.hash],
          [genericResult.Message, tx.hash],
          [failedResult.Message, tx.hash],
        ],
      );
      assert.equal(await read(l2, "L2FeeLedger", a.L2FeeLedger, "claimableETHWei", []), amount);
      save("mixed-delivery.json", {
        publicDelivery: {
          transaction: publicTx.hash,
          sender: publicTx.from,
          message: assetResult.Message,
          earnedWei: assetFee,
        },
        workerBatch: {
          transaction: tx.hash,
          sender: tx.from,
          earnedWei: workerFee,
          asset: assetResult,
          generic: genericResult,
          failed: failedResult,
        },
        claimableETHWei: amount,
        waiting: sourceLogs[2].args.messageID,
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
        "1",
        String(amount),
        native ? l1Recipient : address,
        l2Refund,
      );
      await sign(3, tx.to, tx.data, BigInt(tx.value));
    }
    await sign(3, a.L2Outbox, calldata("L2Outbox", "closeAssetSending", [outbound, asset, 1, 2]));
  } else if (action === "asset-burn-v2") {
    assert.equal(m.GenericBridge.EpochCapacity, 2);
    const tx = cli("prepare-send", "m2e", "asset", asset, "2", "1", address, m.LiquidRecipient);
    await sign(3, tx.to, tx.data, BigInt(tx.value));
  } else if (action === "asset-retire") {
    if (metis) {
      // The pending withdrawal remains a liability until its proven retirement is refunded.
      const pendingID = (await events(l2, "L2Outbox", a.L2Outbox, "MessageAppended")).at(-1).args
        .messageID;
      await sendL1("L1BridgeDispatcher", cfg.l1Dispatcher, "setMessageDisabled", [pendingID, true]);
    }
    const [
      {
        args: { boundary },
      },
    ] = await events(l1, "L1BridgeHub", cfg.l1Hub, "AssetSendingClosed");
    assert.equal(boundary.closeSourceNonce, mixed ? 5n : 2n);
    const key = assetSlot("ASSET_CLOSURE_SLOT", source, asset);
    const p = await opening(l1, cfg.l1Hub, [key], origin.blockHash);
    await sign(
      3,
      a.L2BridgeDispatcher,
      calldata("L2BridgeDispatcher", "retireAssetReceiving", [
        boundary,
        originID,
        p.accountProof,
        entry(p, key).proof,
      ]),
    );
    await sign(3, a.L2BridgeDispatcher, calldata("L2BridgeDispatcher", "pauseDelivery", [true]));
    await sign(3, retirementWorker, "0x", 25000000000000000n);
    await sign(3, m.FeeLedgerOwner, "0x", 25000000000000000n);
  } else if (action === "asset-release") {
    const checkpoint = await accepted("asset-return");
    const { height, id, record } = checkpoint;
    const releasedRoots = [];
    for (const epoch of native ? [0] : [0, 1])
      releasedRoots.push(await releaseEpoch(epoch, checkpoint));
    const [
      {
        args: { entitlement },
      },
    ] = await events(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "RefundEntitlementCreated");
    const msgs = await events(l1, "L1BridgeHub", cfg.l1Hub, "MessageAppended");
    const msg = msgs.find(({ args }) => args.messageID === entitlement.messageID);
    assert.equal(msg.args.sourceNonce, mixed ? 4n : 1n);
    const original = load(file("asset-locked.json")).sends[1];
    assert.equal(msg.args.envelope, original.envelope);
    assert.equal(msg.args.messageID, original.messageID);
    if (!native) save("asset-retired-weight.json", await weight(80000n));
    const refund = cli(
      "prepare-refund",
      "e2m",
      entitlement.messageID,
      String(height),
      id,
      refundIndex(),
    );
    assert.equal(refund.status, "eligible");
    assert.equal(refund.recipient.toLowerCase(), entitlement.refundRecipient.toLowerCase());
    const principal = async () => ({
      balance: await readL1Token(refund.recipient),
      locked: await read(l1, "L1BridgeEscrow", cfg.l1Escrow, "lockedPrincipal", [l1Token]),
    });
    const before = native ? undefined : await principal();
    if (existsSync(file("browser-refunds"))) {
      const payment = browserRefund("e2m", msg.transactionHash, entitlement.messageID);
      assert.equal((await l1.waitForTransactionReceipt({ hash: payment.hash })).status, "success");
    } else await txL1(refund);
    assert.equal(
      cli("prepare-refund", "e2m", entitlement.messageID, String(height), id).status,
      "paid",
    );
    assert.equal(
      await read(l1, "L1BridgeDispatcher", cfg.l1Dispatcher, "refundPaid", [entitlement.messageID]),
      true,
    );
    if (before) {
      const after = await principal();
      assert.equal(after.balance - before.balance, pending);
      assert.equal(before.locked - after.locked, pending);
      save("refund-ethereum.json", {
        sourceTransaction: msg.transactionHash,
        id: entitlement.messageID,
        recipient: refund.recipient,
        before,
        after,
      });
    }
    const baseline = load(file("asset-locked.json"));
    const outstanding = delivered - returned;
    const fees = BigInt(baseline.fees);
    assert.equal(
      await readL1Token(cfg.l1Escrow),
      BigInt(baseline.initialEscrow) + outstanding + (eth ? fees : 0n),
    );
    if (!eth)
      assert.equal(
        await read(l1, "L1BridgeEscrow", cfg.l1Escrow, "lockedPrincipal", [l1Token]),
        BigInt(baseline.initialEscrow) + outstanding,
      );
    assert.equal(
      await read(l2, "L2FeeLedger", a.L2FeeLedger, "totalEarnedETHWei"),
      fees - BigInt(baseline.waitingFee ?? 0),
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
    const [
      {
        args: { boundary },
      },
    ] = await events(l2, "L2Outbox", a.L2Outbox, "AssetSendingClosed");
    assert.equal(boundary.closeSourceNonce, 2n);
    const key = assetSlot("ASSET_CLOSURE_SLOT", outbound, asset);
    const p = await opening(l2, a.L2Outbox, [key], record.postAnchor.executionBlockHash);
    await sendL1("L1BridgeDispatcher", cfg.l1Dispatcher, "retireAssetReceiving", [
      boundary,
      height,
      id,
      p.accountProof,
      entry(p, key).proof,
    ]);
    const tx = cli("prepare-execution", "m2e", "1", String(height), id);
    const terminal = await txL1(tx);
    await txL1(tx);
    save("asset-l1-terminal.json", {
      block: terminal.blockHash,
      transaction: terminal.transactionHash,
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
      refundedMessage: entitlement.messageID,
    });
  } else if (action === "asset-refund-l2") {
    const [
      {
        args: { entitlement },
      },
    ] = await events(l1, "L1BridgeDispatcher", cfg.l1Dispatcher, "RefundEntitlementCreated");
    const msgs = await events(l2, "L2Outbox", a.L2Outbox, "MessageAppended");
    const msg = msgs.find(({ args }) => args.messageID === entitlement.messageID);
    assert.equal(msg.args.sourceNonce, 1n);
    const refund = cli("prepare-refund", "m2e", entitlement.messageID, originID, refundIndex());
    assert.equal(refund.status, "eligible");
    assert.equal(refund.recipient.toLowerCase(), entitlement.refundRecipient.toLowerCase());
    assert.equal(refund.recipient.toLowerCase(), l2Refund.toLowerCase());
    const beforeRefund = native
      ? undefined
      : {
          balance: await readL2Token(l2Refund),
          supply: await read(l2, "BridgedERC20", token, "totalSupply"),
        };
    if (existsSync(file("browser-refunds"))) {
      const payment = browserRefund("m2e", msg.transactionHash, entitlement.messageID);
      const raw = await l2.request({
        method: "eth_getRawTransactionByHash",
        params: [payment.hash],
      });
      assert(raw && keccak256(raw) === payment.hash);
      signed.push(raw);
    } else await sign(3, refund.to, refund.data);
    const accruals = await events(l2, "L2FeeLedger", a.L2FeeLedger, "ExecutorFeeAccrued");
    assert.equal(accruals.length, mixed ? 3 : 2);
    const workers = await Promise.all(
      accruals.map(({ transactionHash }) => l2.getTransaction({ hash: transactionHash })),
    );
    if (mixed) assert.equal(workers[0].from.toLowerCase(), m.LiquidRecipient.toLowerCase());
    assert.equal(workers.at(-2).from.toLowerCase(), worker.toLowerCase());
    assert.equal(workers.at(-1).from.toLowerCase(), retirementWorker.toLowerCase());
    const earned = accruals.reduce((sum, event) => sum + event.args.amountWei, 0n);
    assert.equal(await read(l2, "L2FeeLedger", a.L2FeeLedger, "claimableETHWei"), earned);
    const beforeClaim = await read(l2, "L2BridgeETH", a.L2ETH, "balanceOf", [m.FeeLedgerOwner]);
    await sign(8, a.L2FeeLedger, calldata("L2FeeLedger", "claimAllETH", [m.FeeLedgerOwner]));
    save("asset-refund-l2.json", {
      sourceTransaction: msg.transactionHash,
      recipient: refund.recipient,
      beforeRefund,
      messageID: entitlement.messageID,
      originID,
      originBlock: origin.blockNumber,
      earned,
      beforeClaim,
    });
  } else if (action === "asset-audit") {
    const { id } = await accepted("asset-refunded");
    const { messageID, earned, beforeClaim, beforeRefund, sourceTransaction, recipient } = load(
      file("asset-refund-l2.json"),
    );
    assert.equal(await read(l2, "L2FeeLedger", a.L2FeeLedger, "claimableETHWei"), 0n);
    assert.equal(
      await read(l2, "L2FeeLedger", a.L2FeeLedger, "totalClaimedETHWei"),
      BigInt(earned),
    );
    assert.equal(
      await read(l2, "L2BridgeETH", a.L2ETH, "balanceOf", [m.FeeLedgerOwner]),
      BigInt(beforeClaim) + BigInt(earned),
    );
    const base = load(file("asset-locked.json"));
    assert.equal(
      await read(l2, "L2BridgeDispatcher", a.L2BridgeDispatcher, "refundPaid", [messageID]),
      true,
    );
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
      assert.equal(supply, BigInt(base.initialSupply) + outstanding + (eth ? BigInt(earned) : 0n));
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
      const root = await read(src, srcABI, outbox, "sealedRoot", [domain, 0n]);
      const identity = bridgeRootIdentityID({
        sourceDomain: domain,
        outboxInstanceId: instance.id,
        bridgeVersion: instance.bridgeVersion,
        epochCapacity: 1n,
        epoch: 0n,
        epochStartNonce: 0n,
        epochCount: 1n,
        rootGlobalCount: 1n,
        root,
      });
      const [certified] = await read(dst, dstABI, dispatcher, "authenticatedRoots", [identity]);
      assert.equal(certified, true);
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
