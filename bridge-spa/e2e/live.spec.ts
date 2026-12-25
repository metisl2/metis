import { test, expect, type Page } from "@playwright/test";
import { copyFileSync, existsSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { fileURLToPath } from "node:url";
import {
  createPublicClient,
  createWalletClient,
  defineChain,
  decodeFunctionData,
  encodeFunctionData,
  erc20Abi,
  formatUnits,
  encodeAbiParameters,
  parseAbiParameters,
  getAddress,
  http,
  isAddressEqual,
  keccak256,
  toHex,
  zeroAddress,
  type Abi,
  type Hash,
  parseAbi,
  parseEventLogs,
  type Address,
  type PublicClient,
  type LocalAccount,
} from "viem";
import { generatePrivateKey, privateKeyToAccount } from "viem/accounts";
import {
  assetRouteABI,
  parseBridgeReceipt,
  type Direction,
  type WalletMessage,
} from "@metisl2/sdk/wallet";
import { messageStatusSlot } from "@metisl2/sdk/bridge";
import { tileFormatV1 } from "@metisl2/sdk/imt";
import {
  bridgeTreeID,
  verifyPublishedRange,
  settlementRecord,
  decodeAcceptedOpening,
} from "@metisl2/sdk/static-execution";
import { firstAuthentication, readCatalog } from "./publication";
import { installLiveWallet, connect, confirm, type Sent } from "./live-wallet";
import type { Pair, Network } from "../src/config";

const root = fileURLToPath(new URL("../../", import.meta.url));
const work = join(root, process.env.METIS_BRIDGE_WORK ?? "build/bridge-devnet");
const site = new URL(process.env.BRIDGE_SITE_URL ?? "http://127.0.0.1:25110/");
const run = promisify(execFile);
const localMake = (target: string, args: string[] = []) =>
  run("make", [target, ...args], { cwd: root, timeout: 15 * 60_000, maxBuffer: 8 * 1024 * 1024 });

const controls = parseAbi([
  "function owner() view returns (address)",
  "function pendingOwner() view returns (address)",
  "function pauseDelivery(bool)",
  "function paused() view returns (bool)",
  "function pauseSending(bool)",
  "function setMessageDisabled(bytes32,bool)",
  "event MessageDisabled(bytes32 indexed messageID,bool disabled)",
  "event SendingPaused(bool paused)",
  "event DeliveryPaused(bool paused)",
]);
const receiver = parseAbi([
  "function result(bytes32) view returns (uint8,uint64)",
  "function sourceDomain() view returns (bytes32)",
  "function callerAddress(bytes32,address) view returns (address)",
  "event MessageExecuted(bytes32 indexed messageID)",
  "event RootAuthenticated(uint64 indexed rootCount,bytes32 indexed root,bytes proof)",
  "function authenticatedRoots(uint64,bytes32) view returns(bytes32)",
]);
type Entry = { direction: Direction; tx: Sent; message: WalletMessage };
async function openMessage(page: Page, entry: Entry) {
  await page.getByRole("navigation").getByRole("button", { name: "Activity" }).click();
  await page.getByLabel("Source transaction hash").fill(entry.tx.hash);
  await page.getByLabel("Source network").selectOption(entry.direction);
  await page.getByRole("button", { name: "Import", exact: true }).click();
  await expect(page.getByText(entry.message.messageID, { exact: true })).toBeVisible();
}

test("browser transfers all fresh assets and generic calls through the persistent dual-chain devnet", async ({
  page,
}, info) => {
  // Only the disposable local network configured by this repository is eligible for funding and restarts.
  if (!["localhost", "127.0.0.1", "[::1]"].includes(site.hostname))
    throw Error("expected a loopback bridge devnet");
  const configResponse = await fetch(new URL("bridge-config.json", site));
  expect(configResponse.ok).toBe(true);
  const { pairs } = (await configResponse.json()) as { pairs: Pair[] };
  expect(pairs).toHaveLength(1);
  const p = pairs[0];
  const client = (net: Network) => {
    const url = new URL(net.rpc, site);
    expect(["localhost", "127.0.0.1", "[::1]"]).toContain(url.hostname);
    return createPublicClient({ transport: http(url.href), cacheTime: 0, pollingInterval: 500 });
  };
  const l1 = client(p.l1),
    l2 = client(p.l2);
  const account = privateKeyToAccount(generatePrivateKey());
  const beneficiary = privateKeyToAccount(generatePrivateKey()).address;
  const sent = await installLiveWallet(page, p, account, site);
  const readStatus = (entry: Entry) =>
    (entry.direction === "e2m" ? l2 : l1)
      .readContract({
        address: entry.direction === "e2m" ? p.l2.dispatcher : p.l1.dispatcher,
        abi: receiver,
        functionName: "result",
        args: [entry.message.messageID],
      })
      .then(([code]) => code);
  // The status command reads the current head. Record each stage before the next Owner action.
  const observations: { messageID: Hash; targetBlock: Hash; status: number; stage: string }[] = [];
  async function observe(entry: Entry, status: number, stage: string | RegExp) {
    const { messageID } = entry.message;
    let observed: (typeof observations)[number];
    await expect
      .poll(async () => {
        const { stdout } = await run(
          process.execPath,
          ["tools/devnet/bridge-network.mjs", work, "status", messageID],
          { cwd: root },
        );
        observed = JSON.parse(stdout).message;
        return observed;
      })
      .toMatchObject({ messageID, status, stage: expect.stringMatching(stage) });
    observations.push(observed!);
  }
  const { deployer, devnetOwner } = (await import(join(root, "tools/bridge/accounts.mjs"))) as {
    deployer: LocalAccount;
    devnetOwner: LocalAccount;
  };
  expect(devnetOwner.address).not.toBe(deployer.address);
  await test.step("verify direct ownership from proxy creation through route activation", async () => {
    const { contracts } = JSON.parse(
      readFileSync(join(work, "bridge-deployment/addresses.json"), "utf8"),
    );
    const events = parseAbi([
      "event OwnershipTransferred(address indexed previousOwner, address indexed newOwner)",
      "event OwnershipTransferStarted(address indexed previousOwner, address indexed newOwner)",
    ]);
    for (const [address, deployment] of [
      [p.l1.outbox, contracts.Hub],
      [p.l1.dispatcher, contracts.Dispatcher],
    ] as const) {
      const blockNumber = BigInt(deployment.blockNumber);
      const proxy = { address, abi: controls, blockNumber };
      expect(await l1.readContract({ ...proxy, functionName: "owner" })).toBe(devnetOwner.address);
      expect(await l1.readContract({ ...proxy, functionName: "pendingOwner" })).toBe(zeroAddress);
      const logs = await l1.getLogs({ address, events, fromBlock: blockNumber, toBlock: "latest" });
      expect(logs).toHaveLength(1);
      expect(logs[0]).toMatchObject({
        eventName: "OwnershipTransferred",
        transactionHash: deployment.transactionHash,
        args: { previousOwner: zeroAddress, newOwner: devnetOwner.address },
      });
    }
  });
  const operations: {
    chainId: number;
    hash: Hash;
    block: Hash;
    method: string;
    enabled: boolean;
    messageID?: Hash;
  }[] = [];
  async function control(
    net: Network,
    method: "pauseSending" | "pauseDelivery" | "setMessageDisabled",
    enabled: boolean,
    id?: Hash,
  ) {
    const ethereum = net === p.l1;
    const rpc = new URL(net.rpc, site).href;
    const client = ethereum ? l1 : l2;
    const owner = ethereum ? devnetOwner : privateKeyToAccount(toHex(3n, { size: 32 }));
    const address = method === "pauseSending" ? net.outbox : net.dispatcher;
    expect(await client.readContract({ address, abi: controls, functionName: "owner" })).toBe(
      owner.address,
    );
    const chain = defineChain({
      id: net.chainId,
      name: net.name,
      nativeCurrency: { name: net.name, symbol: ethereum ? "ETH" : "METIS", decimals: 18 },
      rpcUrls: { default: { http: [rpc] } },
    });
    const wallet = createWalletClient({ account: owner, chain, transport: http(rpc) });
    const data =
      method === "setMessageDisabled"
        ? encodeFunctionData({ abi: controls, functionName: method, args: [id!, enabled] })
        : encodeFunctionData({ abi: controls, functionName: method, args: [enabled] });
    const hash = await wallet.sendTransaction({ to: address, data, gas: 300000n });
    console.log("Control submitted", net.chainId, method, enabled, hash);
    const receipt = await client.waitForTransactionReceipt({ hash });
    expect(receipt.transactionHash, "control transaction replaced").toBe(hash);
    expect(getAddress(receipt.from)).toBe(owner.address);
    expect(getAddress(receipt.to!)).toBe(getAddress(address));
    expect((await client.getTransaction({ hash })).input).toBe(data);
    expect(receipt.status).toBe("success");
    const logs = receipt.logs.filter((log) => isAddressEqual(log.address, address));
    if (method === "setMessageDisabled") {
      expect(
        parseEventLogs({ abi: controls, logs, eventName: "MessageDisabled" }).map((e) => e.args),
      ).toEqual([{ messageID: id, disabled: enabled }]);
      expect(
        await client.getStorageAt({
          address,
          slot: messageStatusSlot(id!),
          blockHash: receipt.blockHash,
          requireCanonical: true,
        }),
      ).toBe(toHex(enabled ? 4 : 0, { size: 32 }));
    } else {
      const eventName = method === "pauseSending" ? "SendingPaused" : "DeliveryPaused";
      expect(parseEventLogs({ abi: controls, logs, eventName }).map((e) => e.args)).toEqual([
        { paused: enabled },
      ]);
      expect(
        await client.readContract({
          address,
          abi: controls,
          blockHash: receipt.blockHash,
          requireCanonical: true,
          functionName: "paused",
        }),
      ).toBe(enabled);
    }
    operations.push({
      chainId: net.chainId,
      hash,
      method,
      enabled,
      messageID: id,
      block: receipt.blockHash,
    });
  }

  const balance = (chain: PublicClient, native: boolean, token: Address, who: Address) =>
    native
      ? chain.getBalance({ address: who })
      : chain.readContract({
          address: token,
          abi: erc20Abi,
          functionName: "balanceOf",
          args: [who],
        });
  const assets = await Promise.all(
    p.assets.map(async (a) => {
      const [ethereum, metis] = await Promise.all(
        [
          [l1, p.l1],
          [l2, p.l2],
        ].map(async (pair) => {
          const [chain, net] = pair as [PublicClient, Network];
          return chain.readContract({
            address: net.registry,
            abi: assetRouteABI,
            functionName: "route",
            args: [a.mappingCommitment],
          });
        }),
      );
      expect(ethereum).toEqual(metis);
      const decimals =
        ethereum[2] === 1
          ? 18
          : await l1.readContract({
              address: ethereum[0],
              abi: erc20Abi,
              functionName: "decimals",
            });
      // Each withdrawal spends a fraction of the deposit. The rest remains observable in the wallet.
      const unit = 10n ** BigInt(Math.max(0, decimals - 6));
      return { ...a, ethereum, metis, decimals, deposit: 7n * unit, withdraw: 3n * unit };
    }),
  );
  expect(assets.map((a) => a.ethereum[2]).sort()).toEqual([1, 2, 3]);
  const standard = assets.find((a) => a.ethereum[2] === 3)!;
  await test.step("fund a new wallet on both chains", async () => {
    await localMake("bridge-devnet-fund", ["ADDRESS=" + account.address]);
    await page.goto(site.href);
    await connect(page);
    await expect
      .poll(() => existsSync(join(work, "routes-ready")), {
        timeout: 15 * 60_000,
        intervals: [5000],
      })
      .toBe(true);
  });
  let resumedApproval = false;
  const send = async (
    direction: Direction,
    asset?: typeof standard,
    failing = false,
  ): Promise<Entry> => {
    const inbound = direction === "e2m",
      from = inbound ? p.l1 : p.l2,
      target = inbound ? p.l2 : p.l1;
    const source = inbound ? l1 : l2,
      dest = inbound ? l2 : l1;
    await page
      .getByRole("navigation")
      .getByRole("button", { name: asset ? "Transfer" : "Messages" })
      .click();
    await page
      .getByRole("button", { name: inbound ? "Deposit" : "Withdraw", exact: true })
      .first()
      .click();
    const principal = asset ? (inbound ? asset.deposit : asset.withdraw) : 0n;
    const payee = inbound ? account.address : beneficiary;
    const targetToken = inbound ? standard.metis[1] : standard.ethereum[0];
    const marker = inbound ? 2n : 3n;
    const genericData = failing
      ? "0xffffffff"
      : encodeFunctionData({
          abi: erc20Abi,
          functionName: "transferFrom",
          args: [account.address, account.address, marker],
        });
    if (asset) {
      await page.getByLabel("Asset", { exact: true }).selectOption(asset.mappingCommitment);
      await page.getByLabel("Amount", { exact: true }).fill(formatUnits(principal, asset.decimals));
      await page.getByLabel("Destination recipient").fill(payee);
    } else {
      await page.getByLabel("Target contract").fill(targetToken);
      await page.getByLabel("Calldata").fill(genericData);
      await page.getByLabel("Target execution gas").fill("100000");
    }
    const review = page.getByRole("button", { name: "Review transaction", exact: true });
    await review.click();
    const native = asset?.ethereum[2] === (inbound ? 1 : 2);
    if (asset && !native) {
      const approval = await confirm(page, sent);
      expect(approval.to).toBe(getAddress(inbound ? asset.ethereum[0] : asset.metis[1]));
      expect(decodeFunctionData({ abi: erc20Abi, data: approval.data })).toEqual({
        functionName: "approve",
        args: [getAddress(inbound ? p.escrow : from.outbox), principal],
      });
      expect((await source.waitForTransactionReceipt({ hash: approval.hash })).status).toBe(
        "success",
      );
      if (!resumedApproval) {
        await page.reload();
        await connect(page);
        await expect(page.getByLabel("Amount", { exact: true })).toHaveValue(
          formatUnits(principal, asset.decimals),
        );
        resumedApproval = true;
      } else {
        await expect(
          page.getByText("Allowance confirmed. Review the transfer to continue."),
        ).toBeVisible();
      }
      await review.click();
    }
    const tx = await confirm(page, sent);
    expect(tx.to).toBe(getAddress(from.outbox));
    const receipt = await source.waitForTransactionReceipt({ hash: tx.hash });
    const messages = parseBridgeReceipt(receipt, from.outbox, {
      direction,
      domain: from.instance.domain,
    });
    expect(messages).toHaveLength(1);
    const message = messages[0];
    expect(getAddress(message.sourceSender)).toBe(account.address);
    expect(tx.value).toBe(message.feeAmount + (native ? principal : 0n));
    expect(from.instance.domain).toBe(message.sourceDomain);
    expect(await source.getTransaction({ hash: tx.hash }).then((t) => getAddress(t.from))).toBe(
      account.address,
    );
    if (asset) {
      if (message.kind !== "asset") throw Error("expected an asset append");
      expect(message.asset).toMatchObject({
        mappingCommitment: asset.mappingCommitment,

        recipient: payee,
        refundRecipient: account.address,
        amount: principal,
      });
    } else {
      if (message.kind !== "generic") throw Error("expected a generic append");
      expect(message.generic).toEqual({
        target: getAddress(targetToken),
        data: genericData,
        targetGas: 100000n,
      });
      const caller = await dest.readContract({
        address: target.factory,
        abi: receiver,
        functionName: "callerAddress",
        args: [message.sourceDomain, account.address],
      });
      expect(caller).not.toBe(account.address);
    }
    await expect(page.getByText(message.messageID, { exact: true })).toBeVisible();
    return { direction, tx, message };
  };
  const entries: Entry[] = [];
  const beforeL2 = await Promise.all(
    assets.map((a) => balance(l2, a.ethereum[2] === 2, a.metis[1], account.address)),
  );
  const beforeL1 = await Promise.all(
    assets.map((a) => balance(l1, a.ethereum[2] === 1, a.ethereum[0], beneficiary)),
  );
  await test.step("hold a deposit before authentication, then resume automatic delivery", async () => {
    await control(p.l2, "pauseDelivery", true);
    const entry = await send("e2m", assets[0]);
    entries.push(entry);
    await expect(page.getByText("Destination delivery is paused")).toBeVisible();
    await control(p.l2, "setMessageDisabled", true, entry.message.messageID);
    await control(p.l2, "pauseDelivery", false);
    await expect(page.getByText("This message is disabled")).toBeVisible();
    await control(p.l1, "pauseSending", true);
    expect(await readStatus(entry)).toBe(4);
    await control(p.l2, "setMessageDisabled", false, entry.message.messageID);
    await control(p.l1, "pauseSending", false);
  });
  for (const a of assets.slice(1))
    entries.push(await test.step("deposit " + a.symbol, () => send("e2m", a)));
  await test.step("verify deposited principal before further wallet spending", async () => {
    for (const entry of entries)
      await expect
        .poll(() => readStatus(entry), { timeout: 8 * 60_000, intervals: [1000, 3000] })
        .toBe(1);
    await observe(entries[0], 1, "succeeded");
    for (const [i, a] of assets.entries())
      expect(await balance(l2, a.ethereum[2] === 2, a.metis[1], account.address)).toBe(
        beforeL2[i] + a.deposit,
      );
  });
  // Verify that a source-scoped Caller can spend an explicit allowance with a smaller frozen budget.
  for (const inbound of [true, false]) {
    const src = inbound ? l1 : l2,
      dst = inbound ? l2 : l1,
      from = inbound ? p.l1 : p.l2,
      to = inbound ? p.l2 : p.l1;
    const rpc = new URL(to.rpc, site).href;
    const domain = await src.readContract({
      address: from.outbox,
      abi: receiver,
      functionName: "sourceDomain",
    });
    const caller = await dst.readContract({
      address: to.factory,
      abi: receiver,
      functionName: "callerAddress",
      args: [domain, account.address],
    });
    const chain = defineChain({
      id: to.chainId,
      name: to.name,
      nativeCurrency: { name: to.name, symbol: inbound ? "METIS" : "ETH", decimals: 18 },
      rpcUrls: { default: { http: [rpc] } },
    });
    const wallet = createWalletClient({ account, chain, transport: http(rpc) });
    const hash = await wallet.writeContract({
      address: inbound ? standard.metis[1] : standard.ethereum[0],
      abi: erc20Abi,
      functionName: "approve",
      args: [caller, 10n],
    });
    expect((await dst.waitForTransactionReceipt({ hash })).status).toBe("success");
  }
  const goodCall = await test.step("call a Metis contract", () => send("e2m"));
  const failedCall = await test.step("call a missing Metis token selector", () =>
    send("e2m", undefined, true));
  entries.push(goodCall, failedCall);
  await test.step("verify executor outcomes, asset credits and source-scoped caller effect", async () => {
    await expect
      .poll(() => readStatus(goodCall), { timeout: 8 * 60_000, intervals: [1000, 3000] })
      .toBe(1);
    expect(await readStatus(failedCall)).toBe(0);
    await expect(page.getByLabel("Gas floor for this attempt")).toBeVisible();
    await expect(page.getByText("Delivery proof or simulation unavailable")).toBeVisible();

    await expect(page.getByRole("button", { name: "Refund principal" })).toHaveCount(0);
    const caller = await l2.readContract({
      address: p.l2.factory,
      abi: receiver,
      functionName: "callerAddress",
      args: [goodCall.message.sourceDomain, account.address],
    });
    expect(
      await l2.readContract({
        address: standard.metis[1],
        abi: erc20Abi,
        functionName: "allowance",
        args: [account.address, caller],
      }),
    ).toBe(8n);
  });
  const withdrawals: Entry[] = [];
  for (const a of assets)
    withdrawals.push(await test.step("withdraw " + a.symbol, () => send("m2e", a)));
  withdrawals.push(await test.step("call an Ethereum contract", () => send("m2e")));
  entries.push(...withdrawals);
  const proofOrigin = new URL(p.mirror, site).href.replace(/\/$/, "");
  const restoredRefs = new Map<Hash, Hash>();
  const firstSeen = new Map<Hash, { live?: number; latest?: number }>();
  const instance = p.l2.instance;
  const capacity = BigInt(instance.capacity);
  const tree = bridgeTreeID({
    sourceDomain: instance.domain,
    bridgeVersion: instance.bridgeVersion,
    epochCapacity: capacity,
  });
  const publicationWait = { timeout: 12 * 60_000, intervals: [2000, 5000] };
  const started = performance.now();
  async function published(epoch: bigint, name: "latest" | "live") {
    const path = proofOrigin + "/v1/trees/" + tree + "/epochs/" + epoch + "/" + name + ".json";
    const response = await fetch(path);
    const catalog = await readCatalog(response, name);
    if (!catalog) {
      console.log(
        "Publication pending",
        epoch,
        name,
        response.status,
        Math.round(performance.now() - started),
      );
      return;
    }
    const { manifest, rootRef } = catalog;
    const {
      identity,
      rootID: rootIdentity,
      evidenceID,
      tileFormatVersion,
      bytes,
      proof,
    } = await verifyPublishedRange(
      new URL(proofOrigin),
      l1,
      {
        ...p.proof,
        dispatcher: p.l1.dispatcher,
        chainId: p.l1.chainId,
        genesisHash: p.l1.genesisHash,
      },
      { tree, epoch, nonce: epoch * capacity },
      rootRef,
    );
    const { acceptedID } = decodeAcceptedOpening(proof);
    expect(tileFormatVersion).toBe(tileFormatV1);
    expect(manifest, path).toEqual({
      tree,
      epoch: String(epoch),
      count: String(identity.epochCount),
      tileFormatVersion,
      rootIdentity,
      evidence: evidenceID,
      rootRef,
    });
    expect(bridgeTreeID(identity), path).toBe(tree);
    expect(identity.epoch, path).toBe(epoch);
    const seen = firstSeen.get(rootRef) ?? {};
    if (seen[name] === undefined) {
      seen[name] = Math.round(performance.now() - started);
      console.log("Publication visible", epoch, name, rootRef, acceptedID, seen[name]);
    }
    firstSeen.set(rootRef, seen);
    return { rootRef, rootIdentity, identity, bytes, acceptedID };
  }
  const proofCoverage: {
    messageID: Hash;
    transaction: Hash;
    rootIdentity: Hash;
    acceptedID: Hash;
    mirrorRootRef: Hash;
    mirrorAcceptedID: Hash;
    firstTransaction: Hash;
    epoch: string;
    sourceNonce: string;
  }[] = [];
  const relayABI = JSON.parse(
    readFileSync(
      join(root, "contracts/out/L1BridgeDispatcher.sol/L1BridgeDispatcher.json"),
      "utf8",
    ),
  ).abi as Abi;
  await test.step("restart the same local deployment with withdrawals outstanding", async () => {
    for (const entry of withdrawals) expect(await readStatus(entry)).toBe(0);
    const held = withdrawals.at(-1)!;
    await control(p.l2, "pauseSending", true);
    await control(p.l1, "setMessageDisabled", true, held.message.messageID);
    await control(p.l2, "pauseSending", false);
    await expect(page.getByText("This message is disabled")).toBeVisible();
    expect(await readStatus(held)).toBe(4);
    await observe(held, 4, "message-disabled");
    const epochs = new Set([0n, ...withdrawals.map((x) => x.message.sourceNonce / capacity)]);
    await expect
      .poll(async () => {
        for (const epoch of epochs) {
          await published(epoch, "live");
          const permanent = await published(epoch, "latest");
          if (permanent) restoredRefs.set(permanent.rootRef, keccak256(permanent.bytes));
        }
        return restoredRefs.size;
      }, publicationWait)
      .toBeGreaterThan(0);
    // Compile while both validators still sign. Rebuilding the fixture and SPA while
    // stopped can span multiple epochs on the three-second minimal-preset network.
    const restartOptions = { cwd: root, timeout: 15 * 60_000, maxBuffer: 8 * 1024 * 1024 };
    await localMake("bridge-devnet-build");
    const resume = () => run("bash", ["tools/devnet/bridge.sh", "up"], restartOptions);
    await localMake("bridge-devnet-down");
    copyFileSync(join(work, "shutdown.committee.log"), join(work, "first-shutdown.committee.log"));
    try {
      await resume();
    } catch (error) {
      // Keep the wallet and its pending messages when a restarted HTTP service
      // briefly resets or refuses a connection during its first readiness probe.
      const stderr = (error as { stderr?: string }).stderr ?? "";
      if (!/curl: \((7|28|52|56)\)/.test(stderr)) throw error;
      await resume();
    }
    expect((await l1.getBlock({ blockNumber: 0n })).hash).toBe(p.l1.genesisHash);
    expect((await l2.getBlock({ blockNumber: BigInt(p.l2.genesisHeight) })).hash).toBe(
      p.l2.genesisHash,
    );
    for (const [ref, digest] of restoredRefs) {
      const object = await fetch(proofOrigin + "/v1/rootrefs/" + ref + ".bin");
      expect(object.ok).toBe(true);
      expect(keccak256(toHex(new Uint8Array(await object.arrayBuffer())))).toBe(digest);
    }
    await page.reload();
    await connect(page);
    // Browser storage must reopen the previously selected withdrawal before any new import.
    await expect(
      page.getByText(withdrawals.at(-1)!.message.messageID, { exact: true }),
    ).toBeVisible();
    await expect(page.getByText("This message is disabled")).toBeVisible();
    await expect(page.getByRole("button", { name: "Execute on Ethereum" })).toHaveCount(0);
    await observe(held, 4, "message-disabled");
    await control(p.l1, "pauseDelivery", true);
    await control(p.l1, "setMessageDisabled", false, held.message.messageID);
    await expect(page.getByText("Destination delivery is paused")).toBeVisible();
    await observe(held, 0, "delivery-paused");
    await control(p.l1, "pauseDelivery", false);
    await observe(held, 0, /^(waiting-for-settlement|waiting-for-usable-proof|ready-to-execute)$/);
    expect(await readStatus(held)).toBe(0);
    await page.getByRole("navigation").getByRole("button", { name: "Activity" }).click();
    await expect(page.locator("section.card button.history-link")).toHaveCount(entries.length);
  });
  let executed = 0;
  for (const entry of withdrawals)
    await test.step("execute " + entry.message.messageID, async () => {
      await openMessage(page, entry);
      const execute = page.getByRole("button", { name: "Execute on Ethereum", exact: true });
      await expect(execute).toBeVisible({ timeout: 12 * 60_000 });
      await execute.click();
      const tx = await confirm(page, sent);
      expect(tx.to).toBe(getAddress(p.l1.dispatcher));
      const receipt = await l1.waitForTransactionReceipt({ hash: tx.hash });
      expect(receipt.status).toBe("success");
      const relay = decodeFunctionData({ abi: relayABI, data: tx.data });
      expect(relay.functionName).toBe("executeMessages");
      expect((await l1.getTransaction({ hash: tx.hash })).gas).toBe(tx.gas);
      const [ranges, floor, strict] = relay.args as [
        {
          rootCount: bigint;
          rootProof: Hash;
          startNonce: bigint;
          messages: { sourceSender: Address; messageType: number; payload: Hash }[];
        }[],
        bigint,
        boolean,
      ];
      expect(strict).toBe(true);
      expect(floor).toBe(0n);
      expect(ranges).toHaveLength(1);
      const range = ranges[0],
        msg = range.messages[0];
      expect(range.startNonce).toBe(entry.message.sourceNonce);
      expect(
        encodeAbiParameters(parseAbiParameters("address,uint8,bytes"), [
          msg.sourceSender,
          msg.messageType,
          msg.payload,
        ]),
      ).toBe(entry.message.envelope);

      // Historical execution can succeed before the publisher sees this Accepted record.
      const epoch = range.startNonce / capacity;
      let match: Awaited<ReturnType<typeof published>>;
      await expect
        .poll(
          async () => {
            const candidates = await Promise.all([
              published(epoch, "latest"),
              published(epoch, "live"),
            ]);
            match = candidates.find((c) => c?.identity.rootGlobalCount === range.rootCount);
            return match ? "matched" : candidates.map((c) => c?.identity.rootGlobalCount ?? "404");
          },
          {
            ...publicationWait,
            message: `published root for epoch ${epoch}, count ${range.rootCount}, transaction ${tx.hash}`,
          },
        )
        .toBe("matched");
      const { identity, rootIdentity, rootRef } = match!;

      // First authentication is durable even if the wallet used a cached root.
      const authenticated = await l1.getContractEvents({
        address: p.l1.dispatcher,
        abi: receiver,
        eventName: "RootAuthenticated",
        args: { rootCount: range.rootCount, root: identity.root },
        fromBlock: BigInt(p.l1.fromBlock),
        toBlock: receipt.blockNumber,
        strict: true,
      });
      expect(authenticated).toHaveLength(1);
      const first = authenticated[0];
      const digest = await l1.readContract({
        address: p.l1.dispatcher,
        abi: receiver,
        functionName: "authenticatedRoots",
        args: [range.rootCount, identity.root],
        blockHash: receipt.blockHash,
        requireCanonical: true,
      });
      const opening = firstAuthentication(first, tx.hash, range.rootProof, digest);
      const [, id] = await l1.readContract({
        address: p.proof.settlement,
        abi: settlementRecord,
        functionName: "readAcceptedRecord",
        args: [opening.height],
        blockHash: first.blockHash,
        requireCanonical: true,
      });
      expect(id).toBe(opening.acceptedID);

      proofCoverage.push({
        messageID: entry.message.messageID,
        transaction: tx.hash,
        rootIdentity,
        acceptedID: opening.acceptedID,
        mirrorRootRef: rootRef,
        mirrorAcceptedID: match!.acceptedID,
        firstTransaction: first.transactionHash,
        epoch: String(identity.epoch),
        sourceNonce: String(entry.message.sourceNonce),
      });
      const results = parseEventLogs({
        abi: receiver,
        eventName: "MessageExecuted",
        logs: receipt.logs.filter((log) => isAddressEqual(log.address, p.l1.dispatcher)),
      });
      expect(results.map((log) => log.args)).toContainEqual({
        messageID: entry.message.messageID,
      });
      await expect(page.getByText("Delivered successfully", { exact: true })).toBeVisible();
      await expect(execute).toBeHidden();
      executed++;
    });

  expect(executed).toBe(4);
  for (const [i, a] of assets.entries())
    expect(await balance(l1, a.ethereum[2] === 1, a.ethereum[0], beneficiary)).toBe(
      beforeL1[i] + a.withdraw,
    );
  const last = withdrawals.at(-1)!;
  await observe(last, 1, "succeeded");
  const caller = await l1.readContract({
    address: p.l1.factory,
    abi: receiver,
    functionName: "callerAddress",
    args: [last.message.sourceDomain, account.address],
  });
  expect(
    await l1.readContract({
      address: standard.ethereum[0],
      abi: erc20Abi,
      functionName: "allowance",
      args: [account.address, caller],
    }),
  ).toBe(7n);
  const positions = new Set(
    entries.map((e) => e.message.sourceDomain + "/" + e.message.sourceNonce),
  );
  expect(positions.size).toBe(entries.length);
  const receipts = await Promise.all(
    sent.map(async (tx) => {
      const chain = tx.chainId === p.l1.chainId ? l1 : l2;
      const r = await chain.getTransactionReceipt({ hash: tx.hash });
      return {
        hash: r.transactionHash,
        blockHash: r.blockHash,
        blockNumber: r.blockNumber.toString(),
        chainId: tx.chainId,
        to: tx.to,
        selector: tx.data.slice(0, 10),
        gasLimit: tx.gas.toString(),
        gasUsed: r.gasUsed.toString(),
        status: r.status,
      };
    }),
  );
  // Registration and the live pointer can both precede durable publication.
  const permanent = new Map<Hash, { rootRef: Hash; acceptedID: Hash }>();
  await expect
    .poll(async () => {
      for (const { epoch, rootIdentity } of proofCoverage) {
        if (permanent.has(rootIdentity)) continue;
        const current = await published(BigInt(epoch), "latest");
        if (current?.rootIdentity === rootIdentity)
          permanent.set(rootIdentity, { rootRef: current.rootRef, acceptedID: current.acceptedID });
      }
      return proofCoverage.every(({ rootIdentity }) => permanent.has(rootIdentity));
    }, publicationWait)
    .toBe(true);
  const result = {
    permanent: Object.fromEntries(permanent),
    ethereumGenesisHash: p.l1.genesisHash,
    metisGenesisHash: p.l2.genesisHash,
    account: account.address,
    beneficiary,
    executed,
    operations,
    observations,
    receipts,
    proofCoverage,
    firstVisibleMs: Object.fromEntries(firstSeen),
    restoredRootRefs: Object.fromEntries(restoredRefs),
    messages: await Promise.all(
      entries.map(async (e) => {
        const destination = e.direction === "e2m" ? l2 : l1,
          net = e.direction === "e2m" ? p.l2 : p.l1;
        const logs = await destination.getContractEvents({
          address: net.dispatcher,
          abi: receiver,
          eventName: "MessageExecuted",
          args: { messageID: e.message.messageID },
          fromBlock: BigInt(net.fromBlock),
          toBlock: "latest",
          strict: true,
        });
        expect(logs).toHaveLength(e === failedCall ? 0 : 1);
        return {
          direction: e.direction,
          sourceReceipt: e.tx.hash,
          messageID: e.message.messageID,
          sourceDomain: e.message.sourceDomain,
          sourceNonce: String(e.message.sourceNonce),
          envelope: e.message.envelope,
          status: await readStatus(e),
          targetReceipt: logs[0]?.transactionHash,
          targetBlock: logs[0]?.blockHash ?? (await destination.getBlock()).hash,
        };
      }),
    ),
  };
  const evidence = join(work, "browser-transactions.json");
  writeFileSync(evidence, JSON.stringify(result, null, 2) + "\n");
  await info.attach("bridge-transactions.json", {
    path: evidence,
    contentType: "application/json",
  });
});
