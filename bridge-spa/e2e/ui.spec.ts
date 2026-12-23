import { expect, test, type Page } from "@playwright/test";
import { readFileSync } from "node:fs";
import {
  decodeAbiParameters,
  encodeAbiParameters,
  encodeEventTopics,
  keccak256,
  parseAbiParameters,
  slice,
  toFunctionSelector,
  toHex,
} from "viem";
import { messageAppended } from "@metisl2/sdk/wallet";

const addr = (i: number) => toHex(i, { size: 20 });
const h = (i: number) => toHex(i, { size: 32 });
const vectors = ["asset", "generic"].map(
  (name) =>
    JSON.parse(
      readFileSync(
        new URL("../../spec/testvectors/bridge/" + name + ".json", import.meta.url),
        "utf8",
      ),
    )[0],
);
const instance = { id: h(5), domain: vectors[0].sourceDomain, bridgeVersion: 1, capacity: 128 };
const network = (id: number, name: string) => ({
  chainId: id,
  name,
  rpc: "/rpc/" + id,
  genesisHash: h(id),
  outbox: addr(1),
  dispatcher: addr(2),
  registry: addr(3),
  factory: addr(4),
  fromBlock: 0,
  instance,
});
const config = {
  name: "Local pair",
  escrow: addr(5),
  l1Origin: addr(6),
  l1: network(1, "Ethereum"),
  l2: network(3, "Metis"),
  mirror: "/mirror",
  assets: [],
  proof: {
    network: h(4),
    instance: h(5),
    registry: addr(7),
    settlement: addr(8),
    receiver: { Account: addr(4), CodeHash: h(1) },
    settlementDeployment: { Account: addr(6), CodeHash: h(3) },
  },
};
for (const width of [1280, 390]) {
  test(`blue theme renders controls and wallet dialog at ${width}px`, async ({
    page,
  }, testInfo) => {
    await page.setViewportSize({ width, height: 900 });
    await page.route("**/bridge-config.json", (route) =>
      route.fulfill({ json: { pairs: [config] } }),
    );
    await page.route("**/rpc/*", (route) => route.abort());
    await page.goto("/");
    await expect(page.locator("header")).toHaveCSS("background-color", "rgb(15, 23, 42)");
    await expect(page.locator("nav [aria-current]")).toHaveCSS("color", "rgb(37, 99, 235)");
    await expect(page.locator(".network-strip")).toHaveCSS(
      "background-color",
      "rgb(239, 246, 255)",
    );
    const primary = page.locator(".primary");
    await expect(primary).toHaveCSS("background-color", "rgb(37, 99, 235)");
    await expect(primary).toHaveCSS("color", "rgb(255, 255, 255)");
    await primary.hover();
    await expect(primary).toHaveCSS("background-color", "rgb(29, 78, 216)");
    const amount = page.getByLabel("Amount", { exact: true });
    await amount.focus();
    await expect(amount).toHaveCSS("outline-color", "rgb(59, 130, 246)");
    await expect(amount).toHaveCSS("outline-style", "solid");
    await expect(page.locator(".route-card")).toBeVisible();
    await page.screenshot({ path: testInfo.outputPath("blue-theme.png"), fullPage: true });
    await page.locator(".wallet-btn").click();
    await expect(page.getByRole("dialog")).toBeVisible();
    await expect(page.locator(".modal")).toHaveCSS("color", "rgb(30, 41, 59)");
    await expect(page.locator(".modal-overlay")).toHaveCSS(
      "background-color",
      "rgba(15, 23, 42, 0.5)",
    );
    await page.keyboard.press("Escape");
    await expect(page.getByRole("dialog")).not.toBeVisible();
  });
}

test("built app recovers both messages, isolates deployments and supports injected wallets on mobile", async ({
  page,
}) => {
  const errors: string[] = [];
  page.on("pageerror", (e) => errors.push(e.message));
  await page.setViewportSize({ width: 390, height: 844 });
  await page.route("**/bridge-config.json", (route) =>
    route.fulfill({
      json: {
        pairs: [
          {
            ...config,
            assets: [
              {
                assetId: vectors[0].message.assetId,
                version: vectors[0].message.mappingVersion,
                symbol: "TST",
              },
            ],
          },
          { ...config, name: "Another pair", proof: { ...config.proof, instance: h(99) } },
        ],
      },
    }),
  );
  const txHash = h(72);
  let disabled = true;
  let delivered = false;
  let unavailable = false;
  await page.route("**/rpc/*", (route) => {
    const { id, method, params } = route.request().postDataJSON();
    if (unavailable && method === "eth_call")
      return route.fulfill({
        json: { jsonrpc: "2.0", id, error: { code: -32000, message: "RPC unavailable" } },
      });
    const chain = Number(new URL(route.request().url()).pathname.split("/").pop());
    const logs = vectors.map((v, i) => ({
      address: addr(1),
      blockHash: h(71),
      transactionHash: txHash,
      blockNumber: "0x1",
      transactionIndex: "0x0",
      logIndex: toHex(i),
      removed: false,
      topics: encodeEventTopics({
        abi: [messageAppended],
        args: {
          messageID: v.messageID,
          sourceDomain: v.sourceDomain,
          sourceNonce: BigInt(v.message.sourceNonce),
        },
      }),
      data: encodeAbiParameters(parseAbiParameters("bytes"), [v.canonical]),
    }));
    const results: Record<string, unknown> = {
      eth_chainId: toHex(chain),
      eth_getBlockByNumber: {
        number: "0x0",
        hash: params?.[0] === "0x1" ? h(71) : h(chain),
        transactions: [],
      },
      eth_getTransactionReceipt: {
        status: "0x1",
        logs,
        transactionHash: txHash,
        blockNumber: "0x1",
        blockHash: h(71),
        transactionIndex: "0x0",
        cumulativeGasUsed: "0x1",
        gasUsed: "0x1",
        logsBloom: "0x",
        type: "0x2",
        effectiveGasPrice: "0x1",
        from: addr(10),
        to: addr(1),
      },
      eth_getCode: "0x",
      eth_call:
        params?.[0]?.data === toFunctionSelector("deliveryPaused()")
          ? h(0)
          : !delivered && params?.[0]?.data?.endsWith(vectors[1].messageID.slice(2))
            ? h(disabled ? 3 : 0)
            : h(1),
    };
    return route.fulfill({ json: { jsonrpc: "2.0", id, result: results[method] } });
  });
  await page.addInitScript(
    ({ account, second }) => {
      const listeners = new Map<string, Function>();
      let rejected = false;
      const provider = {
        on: (k: string, v: Function) => listeners.set(k, v),
        removeListener: (k: string) => listeners.delete(k),
        request: async ({ method }: { method: string }) => {
          if (method === "eth_requestAccounts" && !rejected) {
            rejected = true;
            throw Error("User rejected connection");
          }
          return [account, second];
        },
      };
      window.addEventListener("eip6963:requestProvider", () =>
        window.dispatchEvent(
          new CustomEvent("eip6963:announceProvider", {
            detail: { info: { name: "Test wallet", uuid: "local" }, provider },
          }),
        ),
      );
    },
    { account: addr(15), second: addr(16) },
  );
  await page.goto("/");
  await page.getByLabel("Amount", { exact: true }).fill("1.25");
  await page.getByLabel("Destination recipient").fill(addr(29));
  await page.getByRole("button", { name: "Connect wallet" }).first().click();
  await page.getByRole("button", { name: "Test wallet" }).click();
  await expect(page.getByRole("alert").last()).toContainText("rejected");
  await page.getByRole("button", { name: "Test wallet" }).click();
  await expect(page.getByLabel("Amount", { exact: true })).toHaveValue("1.25");
  await expect(page.getByLabel("Destination recipient")).toHaveValue(addr(29));
  await page.locator(".wallet-btn").click();
  await page.getByLabel("Active account").selectOption({ index: 1 });
  await expect(page.locator(".wallet-btn")).toContainText("00010");
  await expect(page.getByLabel("Amount", { exact: true })).toHaveValue("");
  await expect(page.getByLabel("Destination recipient")).toHaveValue("");
  await page.getByRole("button", { name: "Activity", exact: true }).click();
  await page.getByLabel("Source transaction hash").fill(txHash);
  await page.getByRole("button", { name: "Import", exact: true }).click();
  await expect(page.getByText("Delivered successfully")).toBeVisible();
  await expect(
    page.getByText(vectors[0].message.amount + " base units", { exact: true }),
  ).toBeVisible();
  await page.getByLabel("Select message").selectOption(vectors[1].messageID);
  await expect(page.getByText(vectors[1].messageID, { exact: true })).toBeVisible();
  await expect(page.getByText("This message is disabled")).toBeVisible();
  await expect(page.getByRole("button", { name: "Execute on Ethereum" })).toHaveCount(0);
  await page.getByRole("button", { name: "Switch to Chinese" }).click();
  await expect(page.getByText("该消息已禁用")).toBeVisible();
  await page.getByRole("button", { name: "Switch to English" }).click();
  disabled = false;
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByText("Waiting for executable target code")).toBeVisible();
  unavailable = true;
  await page.getByRole("button", { name: "Refresh" }).click();
  await expect(page.getByText("Status temporarily unavailable")).toBeVisible();
  await expect(page.getByText(vectors[1].messageID, { exact: true })).toBeVisible();
  unavailable = false;
  delivered = true;
  await page.reload();
  await expect(page.getByText(vectors[1].messageID, { exact: true })).toBeVisible();
  await expect(page.getByText("Delivered successfully")).toBeVisible();
  await page.getByRole("button", { name: "Switch to Chinese" }).click();
  await expect(page.getByRole("heading", { name: "消息详情" })).toBeVisible();
  await page.getByLabel("部署", { exact: true }).selectOption({ label: "Another pair" });
  await expect(page.getByText("本机发出的交易会显示在此。", { exact: false })).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
  expect(errors).toEqual([]);
});

test("re-quotes Generic on changed tariff, verifies wallet genesis, then saves the submitted hash before mining", async ({
  page,
}) => {
  const txHash = h(111),
    account = addr(11);
  let maxTargetGas = 160000,
    maxDataBytes = 4096;
  let height = 3;
  let feeVersion = 1,
    pauseAfterSimulation = false,
    sendingPaused = false,
    receiptReady = false;
  const instanceMessage = vectors[1];
  await page.route("**/bridge-config.json", (route) =>
    route.fulfill({ json: { pairs: [config] } }),
  );
  await page.route("**/rpc/*", (route) => {
    const { id, method, params } = route.request().postDataJSON();
    const chain = Number(new URL(route.request().url()).pathname.split("/").pop());
    const latest = h(100 + height);
    const fixed = { blockHash: latest, requireCanonical: true };
    let result: unknown;
    switch (method) {
      case "eth_chainId":
        result = toHex(chain);
        break;
      case "eth_getBlockByNumber":
        result = {
          number: params[0] === "latest" ? toHex(height) : params[0],
          hash: params[0] === "0x2" ? h(71) : params[0] === "latest" ? latest : h(chain),
          transactions: [],
          baseFeePerGas: "0x1",
        };
        break;
      case "eth_maxPriorityFeePerGas":
        result = "0x1";
        break;
      case "eth_estimateGas":
        result = "0x12345";
        break;
      case "eth_getTransactionCount":
        result = "0x0";
        break;
      case "eth_call":
        if (params[0].data === toFunctionSelector("sendingPaused()")) {
          expect(params[1]).toEqual(fixed);
          result = h(sendingPaused ? 1 : 0);
        } else if (
          params[0].data.startsWith(
            toFunctionSelector("sendGeneric(address,bytes,uint64,bytes32,uint64)"),
          )
        ) {
          if (pauseAfterSimulation) {
            height++;
            sendingPaused = true;
          }
          result = "0x";
        } else if (
          params[0].data === toFunctionSelector("maxTargetGas()") ||
          params[0].data === toFunctionSelector("maxDataBytes()")
        ) {
          expect(params[0].to).toBe(config.l1.outbox);
          expect(params[1]).toEqual(fixed);
          result = toHex(
            params[0].data === toFunctionSelector("maxTargetGas()") ? maxTargetGas : maxDataBytes,
            { size: 32 },
          );
        } else if (
          params[0].data.startsWith(toFunctionSelector("quoteGenericFee(address,bytes,uint64)"))
        ) {
          expect(chain).toBe(config.l1.chainId);
          expect(params[0].to).toBe(config.l1.outbox);
          expect(params[1]).toEqual(fixed);
          const [target, data, gas] = decodeAbiParameters(
            parseAbiParameters("address,bytes,uint64"),
            slice(params[0].data, 4),
          );
          expect(target.toLowerCase()).toBe(addr(171));
          expect(data).toBe("0xaabbcc");
          result = encodeAbiParameters(parseAbiParameters("bytes32,uint256,uint64,uint64,uint64"), [
            instance.domain,
            gas + 1n,
            BigInt(feeVersion),
            544n,
            gas,
          ]);
        } else if (params[0].data.startsWith(toFunctionSelector("callerAddress(bytes32,address)")))
          result = h(10);
        else if (params[0].data.startsWith(toFunctionSelector("messageStatus(bytes32)")))
          result = h(2);
        else result = "0x";
        break;
      case "eth_getTransactionReceipt":
        result = receiptReady
          ? {
              status: "0x1",
              transactionHash: txHash,
              blockNumber: "0x2",
              blockHash: h(71),
              logs: [
                {
                  address: addr(1),
                  blockHash: h(71),
                  transactionHash: txHash,
                  blockNumber: "0x2",
                  transactionIndex: "0x0",
                  logIndex: "0x0",
                  removed: false,
                  topics: encodeEventTopics({
                    abi: [messageAppended],
                    args: {
                      messageID: instanceMessage.messageID,
                      sourceDomain: instance.domain,
                      sourceNonce: BigInt(instanceMessage.message.sourceNonce),
                    },
                  }),
                  data: encodeAbiParameters(parseAbiParameters("bytes"), [
                    instanceMessage.canonical,
                  ]),
                },
              ],
              transactionIndex: "0x0",
              cumulativeGasUsed: "0x1",
              gasUsed: "0x1",
              logsBloom: "0x",
              type: "0x2",
              effectiveGasPrice: "0x1",
              from: account,
              to: addr(1),
            }
          : null;
        break;
      default:
        throw Error("unexpected " + method);
    }
    return route.fulfill({ json: { id, jsonrpc: "2.0", result } });
  });
  await page.addInitScript(
    ({ account, txHash, genesis }) => {
      let chain = "0x3";
      const provider = {
        request: async ({
          method,
          params,
        }: {
          method: string;
          params?: Record<string, string>[];
        }) => {
          switch (method) {
            case "eth_requestAccounts":
            case "eth_accounts":
              return [account];
            case "eth_chainId":
              return chain;
            case "wallet_switchEthereumChain":
              chain = params![0].chainId;
              sessionStorage.setItem("switched", chain);
              return null;
            case "eth_getBlockByNumber":
              return {
                number: "0x0",
                hash: sessionStorage.getItem("bad-genesis") ?? genesis,
                transactions: [],
              };
            case "eth_sendTransaction":
              if (!sessionStorage.getItem("rejected-signature")) {
                sessionStorage.setItem("rejected-signature", "1");
                throw Object.assign(Error("User rejected signature"), { code: 4001 });
              }
              sessionStorage.setItem("sent", JSON.stringify(params![0]));
              return txHash;
            default:
              throw Error(method);
          }
        },
      };
      window.addEventListener("eip6963:requestProvider", () =>
        window.dispatchEvent(
          new CustomEvent("eip6963:announceProvider", {
            detail: { info: { name: "Signing wallet", uuid: "wallet" }, provider },
          }),
        ),
      );
    },
    { account, txHash, genesis: h(1) },
  );
  await page.goto("/");
  await page.getByRole("button", { name: "Messages", exact: true }).click();
  await page.locator("header").getByRole("button", { name: "Connect wallet" }).click();
  await page.getByRole("button", { name: "Signing wallet" }).click();
  const review = page.getByRole("button", { name: "Review transaction" });
  await page.getByLabel("Target contract").fill("0x00000000000000000000000000000000000000Ab");
  await page.getByLabel("Calldata", { exact: true }).fill("0xaabbcc");
  await page.getByLabel("Target execution gas").fill("160000");
  await expect(page.getByRole("alert")).toContainText("address or its checksum");
  await expect(review).toBeDisabled();
  await page.getByLabel("Target contract").fill(addr(171));
  await expect(page.getByText("Quoted service fee · 0.000000000000160001 ETH")).toBeVisible();
  await expect(page.getByText("Source Outbox maximum · 160000 gas")).toBeVisible();
  await page.getByLabel("Target execution gas").fill("160001");
  await expect(page.getByRole("alert")).toContainText("exceeds the source Outbox maximum");
  await expect(review).toBeDisabled();
  height++;
  maxTargetGas = 170000;
  maxDataBytes = 2;
  await page.getByRole("button", { name: "Refresh quote" }).click();
  await expect(page.getByRole("alert")).toContainText("Calldata exceeds");
  await expect(page.getByText("Call data · 3 bytes")).toBeVisible();
  height++;
  maxDataBytes = 3;
  await page.getByRole("button", { name: "Refresh quote" }).click();
  await expect(page.getByText("Quoted service fee · 0.000000000000160002 ETH")).toBeVisible();
  await page.getByLabel("Target execution gas").fill("90000");
  await expect(page.getByText("Quoted service fee · 0.000000000000090001 ETH")).toBeVisible();
  await page.getByRole("button", { name: "Review transaction" }).click();
  const confirm = page.getByRole("button", { name: "Confirm in wallet" });
  await expect(confirm).toBeVisible();
  height++;
  maxDataBytes = 0;
  await confirm.click();
  await expect(page.getByRole("alert")).toContainText("Generic limit exceeded");
  await expect(page.getByText("Transaction data")).toHaveCount(0);
  expect(await page.evaluate(() => sessionStorage.getItem("sent"))).toBeNull();
  height++;
  maxDataBytes = 5;
  await page.getByRole("button", { name: "Retry simulation" }).click();
  await expect(confirm).toBeVisible();
  height++;
  feeVersion = 2;
  await confirm.click();
  await expect(page.getByRole("alert")).toContainText("Quote changed");
  expect(await page.evaluate(() => sessionStorage.getItem("sent"))).toBeNull();
  await page.evaluate(() => sessionStorage.setItem("bad-genesis", "0x" + "00".repeat(32)));
  await confirm.click();
  await expect(page.getByRole("alert")).toContainText("network changed");
  expect(await page.evaluate(() => sessionStorage.getItem("sent"))).toBeNull();
  await page.evaluate(() => sessionStorage.removeItem("bad-genesis"));
  pauseAfterSimulation = true;
  await confirm.click();
  await expect(page.getByRole("alert")).toContainText("Bridge sending is paused");
  expect(await page.evaluate(() => sessionStorage.getItem("rejected-signature"))).toBeNull();
  pauseAfterSimulation = false;
  height++;
  sendingPaused = false;
  await confirm.click();
  await expect(page.getByRole("alert")).toContainText("rejected");
  expect(await page.evaluate(() => sessionStorage.getItem("sent"))).toBeNull();
  await confirm.click();
  await expect(page.getByText("Awaiting source receipt")).toBeVisible();
  expect(await page.evaluate(() => sessionStorage.getItem("switched"))).toBe("0x1");
  const sent = await page.evaluate(() => JSON.parse(sessionStorage.getItem("sent")!));
  expect(sent.to.toLowerCase()).toBe(addr(1));
  expect(sent.value).toBe(toHex(90001));
  expect(sent.data.slice(10 + 2 * 64, 10 + 3 * 64)).toBe(toHex(90000, { size: 32 }).slice(2));
  expect(sent.data.slice(10 + 4 * 64, 10 + 5 * 64)).toBe(toHex(2, { size: 32 }).slice(2));
  receiptReady = true;
  await page.reload();
  await expect(page.getByText("Target call failed permanently")).toBeVisible();
  await expect(page.getByRole("button", { name: "Refund principal" })).toHaveCount(0);
});

test("manual ABI bytes and late quotes stay with their source deployment", async ({ page }) => {
  const second = {
    ...config,
    name: "Other deployment",
    proof: { ...config.proof, instance: h(17) },
    l1: { ...config.l1, outbox: addr(44) },
    l2: { ...config.l2, outbox: addr(45) },
  };
  await page.route("**/bridge-config.json", (route) =>
    route.fulfill({ json: { pairs: [config, second] } }),
  );
  let ceiling = 35;
  let quoted!: () => void, proceed!: () => void, finished!: () => void;
  const started = new Promise<void>((resolve) => {
    quoted = resolve;
  });
  const delayed = new Promise<void>((resolve) => {
    proceed = resolve;
  });
  const replied = new Promise<void>((resolve) => {
    finished = resolve;
  });
  await page.route("**/rpc/*", async (route) => {
    const { id, method, params } = route.request().postDataJSON();
    const chain = Number(route.request().url().split("/").pop());
    const height = chain === 1 && ceiling === 36 ? 2 : 1;
    const hash = h(chain * 100 + height);
    let result: unknown;
    let pending = false;
    if (method === "eth_chainId") result = toHex(chain);
    else if (method === "eth_getBlockByNumber")
      result =
        params[0] === "0x0"
          ? { number: "0x0", hash: h(chain), transactions: [] }
          : { number: toHex(height), hash, transactions: [] };
    else if (method === "eth_call") {
      expect(params[1]).toEqual({ blockHash: hash, requireCanonical: true });
      const { to, data } = params[0];
      const other = [addr(44), addr(45)].includes(to.toLowerCase());
      if (data === toFunctionSelector("maxDataBytes()"))
        result = h(other ? 12 : chain === 1 ? ceiling : 0);
      else if (data === toFunctionSelector("maxTargetGas()"))
        result = h(other ? 20 : chain === 1 ? 160000 : 90);
      else if (data === toFunctionSelector("sendingPaused()")) result = h(0);
      else if (data.startsWith(toFunctionSelector("quoteGenericFee(address,bytes,uint64)"))) {
        const [, bytes] = decodeAbiParameters(
          parseAbiParameters("address,bytes,uint64"),
          slice(data, 4),
        );
        expect(bytes).toBe(toFunctionSelector("set(uint256)") + h(42).slice(2));
        quoted();
        await delayed;
        pending = true;
        result = encodeAbiParameters(parseAbiParameters("bytes32,uint256,uint64,uint64,uint64"), [
          instance.domain,
          111n,
          1n,
          576n,
          1n,
        ]);
      }
    }
    await route.fulfill({ json: { jsonrpc: "2.0", id, result } });
    if (pending) finished();
  });
  await page.goto("/");
  await page.getByRole("button", { name: "Messages", exact: true }).click();
  await page.getByLabel("Target contract").fill(addr(17));
  await page.getByRole("button", { name: "ABI", exact: true }).click();
  await page.getByLabel("Contract ABI (JSON)").fill(
    JSON.stringify([
      {
        type: "function",
        name: "set",
        inputs: [{ type: "uint256", name: "value" }],
        outputs: [],
      },
    ]),
  );
  await page.getByLabel("value · uint256").fill("42");
  await page.getByLabel("Target execution gas").fill("1");
  await expect(page.getByText("Call data · 36 bytes")).toBeVisible();
  await expect(page.getByRole("alert")).toContainText("Calldata exceeds");
  ceiling = 36;
  await page.getByRole("button", { name: "Refresh quote" }).click();
  await started;
  await page.getByRole("button", { name: "Withdraw", exact: true }).click();
  await expect(page.getByText("Source Outbox maximum · 90 gas · 0 bytes")).toBeVisible();
  await page.getByLabel("Deployment", { exact: true }).selectOption({ label: "Other deployment" });
  await expect(page.getByText("Source Outbox maximum · 20 gas · 12 bytes")).toBeVisible();
  proceed();
  await replied;
  await expect(page.getByText("Source Outbox maximum · 20 gas · 12 bytes")).toBeVisible();
  await expect(page.getByText(/Quoted service fee/)).toHaveCount(0);
});

test("ABI lookup uses the destination chain and a late response cannot replace manually entered calldata", async ({
  page,
}) => {
  const abi = [{ type: "function", name: "decimals", inputs: [], outputs: [{ type: "uint8" }] }];
  await page.route("**/bridge-config.json", (route) =>
    route.fulfill({
      json: { pairs: [{ ...config, l2: { ...config.l2, explorerApi: "/explorer" } }] },
    }),
  );
  await page.route("**/rpc/*", (route) => {
    const { id, method } = route.request().postDataJSON(),
      chain = Number(route.request().url().split("/").pop());
    return route.fulfill({
      json: {
        id,
        jsonrpc: "2.0",
        result: method === "eth_chainId" ? toHex(chain) : { hash: h(chain), transactions: [] },
      },
    });
  });
  let proceed!: () => void;
  const delayed = new Promise<void>((r) => {
    proceed = r;
  });
  let requests = 0;
  await page.route("**/explorer?*", async (route) => {
    const params = new URL(route.request().url()).searchParams;
    expect(params.get("chainid")).toBe("3");
    expect(params.get("address")).toBe(addr(17));
    expect(params.get("action")).toBe("getabi");
    if (++requests === 2) await delayed;
    await route.fulfill({ json: { status: "1", result: JSON.stringify(abi) } });
  });
  await page.goto("/");
  await page.getByRole("button", { name: "Messages", exact: true }).click();
  await page.getByLabel("Target contract").fill(addr(17));
  await page.getByRole("button", { name: "ABI", exact: true }).click();
  await page.getByRole("button", { name: "Fetch verified ABI" }).click();
  await expect(page.getByRole("combobox", { name: /Function/ })).toHaveValue("0");
  await expect(page.getByText("Call data · 4 bytes")).toBeVisible();
  await page.getByRole("button", { name: "Hex", exact: true }).click();
  await expect(page.getByLabel("Calldata")).toHaveValue("0x313ce567");
  await page.getByRole("button", { name: "ABI", exact: true }).click();
  await page.getByRole("button", { name: "Fetch verified ABI" }).click();
  await page.getByRole("button", { name: "Hex", exact: true }).click();
  await page.getByLabel("Calldata").fill("0xabcd");
  const response = page.waitForResponse((res) => res.url().includes("/explorer?"));
  proceed();
  await response;
  await expect(page.getByLabel("Calldata")).toHaveValue("0xabcd");
  await page.getByLabel("Target contract").fill(addr(18));
  await page.getByRole("button", { name: "ABI", exact: true }).click();
  await expect(page.getByLabel("Contract ABI (JSON)")).toHaveValue("");
  await expect(page.getByRole("combobox", { name: /Function/ })).toHaveCount(0);
});

async function installBridgeWallet(page: Page, account: string) {
  await page.addInitScript(
    ({ account, genesis, tx, retry }) => {
      const provider = {
        request: async ({
          method,
          params,
        }: {
          method: string;
          params?: { data: string; value: string }[];
        }) => {
          if (method === "eth_accounts" || method === "eth_requestAccounts") return [account];
          if (method === "eth_chainId") return "0x1";
          if (method === "eth_getBlockByNumber")
            return { number: "0x0", hash: genesis, transactions: [] };
          if (method === "eth_sendTransaction") {
            const next = sessionStorage.getItem("signedTransaction") ? retry : tx;
            sessionStorage.setItem("signedTransaction", params![0].data);
            sessionStorage.setItem("signedValue", params![0].value);
            return next;
          }
          throw Error(method);
        },
      };
      window.addEventListener("eip6963:requestProvider", () =>
        window.dispatchEvent(
          new CustomEvent("eip6963:announceProvider", {
            detail: { info: { uuid: "refund", name: "Bridge wallet" }, provider },
          }),
        ),
      );
    },
    { account, genesis: h(1), tx: h(73), retry: h(74) },
  );
}

function assetReceipt(v: (typeof vectors)[number], source: string, account: string) {
  const log = {
    address: addr(1),
    blockNumber: "0x1",
    blockHash: h(13),
    transactionHash: source,
    logIndex: "0x0",
    transactionIndex: "0x0",
    removed: false,
    topics: encodeEventTopics({
      abi: [messageAppended],
      args: {
        messageID: v.messageID,
        sourceDomain: v.sourceDomain,
        sourceNonce: BigInt(v.message.sourceNonce),
      },
    }),
    data: encodeAbiParameters(parseAbiParameters("bytes"), [v.canonical]),
  };
  const receipt = {
    status: "0x1",
    logs: [log],
    transactionHash: source,
    blockHash: log.blockHash,
    blockNumber: log.blockNumber,
    transactionIndex: "0x0",
    from: account,
    to: addr(1),
    type: "0x2",
    cumulativeGasUsed: "0x1",
    gasUsed: "0x1",
    effectiveGasPrice: "0x1",
    logsBloom: "0x",
  };
  return { log, receipt };
}

// Preserve the application, SDK status checks, simulation and wallet boundary.
// Only proof discovery is stubbed to control what changes during confirmation.
for (const change of ["disable", "pause", "retire"] as const)
  test("recheck withdrawal before signing after " + change, async ({ page }) => {
    const v = JSON.parse(
      readFileSync(new URL("../../spec/testvectors/bridge/asset.json", import.meta.url), "utf8"),
    )[1];
    const source = h(72),
      account = addr(12);
    const { receipt } = assetReceipt(v, source, account);
    let confirming = false,
      changed = false;
    await page.route("**/bridge-config.json", (route) =>
      route.fulfill({
        json: {
          pairs: [
            { ...config, l2: { ...config.l2, instance: { ...instance, domain: v.sourceDomain } } },
          ],
        },
      }),
    );
    await page.route("**/assets/static-execution-*.js", (route) =>
      route.fulfill({
        contentType: "text/javascript",
        body: `export const bridgeTreeID=()=>0,settlementRecord=[],discoverStaticExecution=async (url,client,to)=>{
        await fetch('/proof');
        return {transactions:[{to:to.dispatcher,data:'0x12345678',value:0n}]}
      }`,
      }),
    );
    await page.route("**/proof", (route) => {
      if (confirming && change !== "pause") changed = true;
      return route.fulfill({ body: "ok" });
    });
    await page.route("**/rpc/*", (route) => {
      const { id, method, params } = route.request().postDataJSON();
      const chain = Number(route.request().url().split("/").pop());
      let result;
      switch (method) {
        case "eth_chainId":
          result = toHex(chain);
          break;
        case "eth_getCode":
          result = "0x01";
          break;
        case "eth_getBlockByNumber":
          result = {
            hash:
              params[0] === "0x0" ? h(chain) : params[0] === "0x1" ? h(13) : h(changed ? 43 : 42),
            number: "0x2a",
            transactions: [],
            baseFeePerGas: "0x1",
          };
          break;
        case "eth_getTransactionReceipt":
          result = params[0] === source ? receipt : null;
          if (change === "disable" && params[0] === h(73)) {
            // The Owner disables the ID again between signing and inclusion.
            // The outer transaction commits without a MessageExecuted event.
            changed = true;
            result = {
              ...receipt,
              transactionHash: h(73),
              blockNumber: "0x2b",
              blockHash: h(43),
              logs: [],
            };
          }
          break;
        case "eth_getTransactionByHash":
          result = null;
          break;
        case "eth_estimateGas":
          if (confirming && change === "pause") changed = true;
          result = changed ? "0x10000" : "0x20000";
          break;
        case "eth_maxPriorityFeePerGas":
        case "eth_getTransactionCount":
          result = "0x1";
          break;
        case "eth_call": {
          const data = params[0].data;
          if (data.startsWith(toFunctionSelector("messageStatus(bytes32)")))
            result = h(changed && change !== "pause" ? 3 : 0);
          else if (data.startsWith(toFunctionSelector("retirementCutoff(bytes32,uint32)")))
            result = h(changed && change === "retire" ? Number(v.message.sourceNonce) + 1 : 0);
          else if (data.startsWith(toFunctionSelector("deliveryPaused()")))
            result = h(changed && change !== "disable" ? 1 : 0);
          else result = "0x";
          break;
        }
        default:
          throw Error(method);
      }
      return route.fulfill({ json: { id, jsonrpc: "2.0", result } });
    });
    await installBridgeWallet(page, account);
    await page.goto("/");
    const button = (name: string) => page.getByRole("button", { name, exact: true });
    await page.locator("header").getByRole("button", { name: "Connect wallet" }).click();
    await button("Bridge wallet").click();
    await button("Activity").click();
    await page.getByLabel("Source network").selectOption("m2e");
    await page.getByLabel("Source transaction hash").fill(source);
    await button("Import").click();
    await button("Execute on Ethereum").click();
    const confirm = button("Confirm in wallet");
    await expect(confirm).toBeEnabled();
    confirming = true;
    await confirm.click();
    if (change === "retire") {
      await expect(page.getByText("State changed.", { exact: false })).toBeVisible();
      await button("Close").click();
      await button("Switch to Chinese").click();
      await expect(button("生成退款凭证")).toBeVisible();
      await expect(page.getByText(/证明可用后请在源链领取本金/)).toBeVisible();
      await button("Switch to English").click();
      await button("Create refund entitlement").click();
      await expect(page.getByRole("dialog")).toContainText(
        "Claim the principal on the source chain",
      );
    } else {
      await expect(
        page.getByText(
          change === "disable" ? "This message is disabled" : "Destination delivery is paused",
        ),
      ).toBeVisible();
      if (change === "pause") {
        await button("Switch to Chinese").click();
        await expect(page.getByText("目标链已暂停投递")).toBeVisible();
        await button("Switch to English").click();
      }
      confirming = false;
      changed = false;
      await button("Refresh").click();
      await button("Execute on Ethereum").click();
    }
    const signed = () => page.evaluate(() => sessionStorage.getItem("signedTransaction"));
    expect(await signed()).toBeNull();
    await confirm.click();
    await expect.poll(signed).toBe("0x12345678");
    if (change === "disable") {
      await expect(page.getByText("Included transaction", { exact: true })).toBeVisible();
      await expect(page.getByText("This message is disabled")).toBeVisible();
      await expect(page.getByText("Delivered successfully")).toHaveCount(0);
      await expect(button("Execute on Ethereum")).toHaveCount(0);
    }
  });

for (const replaced of [true, false])
  test(
    replaced
      ? "refund rechecks the same height and requires review after replacement"
      : "refund keeps the reviewed canonical record as the tip advances",
    async ({ page }) => {
      const v = vectors[0],
        source = h(72),
        account = addr(12);
      const postType =
        "(uint64,bytes32,bytes32,uint64,bytes32,bytes32,(bool,bytes32,bytes32,uint64))";
      const post = [40n, h(0), h(0), 29n, h(29), h(30), [false, h(0), h(0), 0n]] as const;
      const entitlementType = "(bytes32,bytes32,bytes32,uint32,uint256,address,bytes32,bytes32)";
      const entitlement = [
        v.sourceDomain,
        v.messageID,
        v.message.assetId,
        v.message.mappingVersion,
        BigInt(v.message.amount),
        v.message.refundRecipient,
        h(15),
        h(16),
      ] as const;
      const { log, receipt } = assetReceipt(v, source, account);
      let accepted = h(50),
        latest = 40;
      let refunded = false,
        orphaned = false,
        settled = false;
      const simulations: string[] = [];
      await page.route("**/bridge-config.json", (route) =>
        route.fulfill({ json: { pairs: [config] } }),
      );
      await page.route("**/rpc/*", async (route) => {
        const { method, params, id } = route.request().postDataJSON();
        const chain = Number(route.request().url().split("/").pop());
        let result;
        switch (method) {
          case "eth_chainId":
            result = toHex(chain);
            break;
          case "eth_getTransactionByHash":
            result = null;
            break;
          case "eth_getTransactionReceipt":
            if ([h(73), h(74)].includes(params[0]) && orphaned) {
              result = null;
              break;
            }
            result =
              params[0] === source
                ? receipt
                : {
                    ...receipt,
                    transactionHash: params[0],
                    logs: [],
                    blockHash: h(42),
                    blockNumber: "0x2",
                    status: params[0] === h(74) ? "0x1" : "0x0",
                  };
            break;
          case "eth_blockNumber":
            result = "0x2a";
            break;
          case "eth_getBlockByNumber":
            result = {
              number: "0x2a",
              hash:
                params[0] === "0x0"
                  ? h(chain)
                  : params[0] === "0x1"
                    ? h(13)
                    : params[0] === "finalized"
                      ? h(44)
                      : h(42),
              transactions: [],
              baseFeePerGas: "0x1",
            };
            break;
          case "eth_getBlockByHash":
            result = { number: "0x1d", hash: h(29), stateRoot: h(30), transactions: [] };
            break;
          case "eth_getLogs": {
            const filter = params[0];
            // Refunds authenticate readAcceptedRecord at the selected height.
            // A RangeAccepted log cannot substitute for that record.
            expect(filter.address).not.toBe(config.proof.settlement);
            if (chain === config.l2.chainId)
              result = [
                {
                  ...log,
                  address: config.l2.dispatcher,
                  topics: [filter.topics[0], v.messageID],
                  data: encodeAbiParameters(parseAbiParameters(entitlementType), [entitlement]),
                },
              ];
            else result = [log];
            break;
          }
          case "eth_getProof":
            result = {
              address: params[0],
              accountProof: ["0x12"],
              nonce: "0x0",
              balance: "0x0",
              storageHash: h(30),
              codeHash: h(31),
              storageProof: params[1].map((key: string) => ({
                key,
                value: "0x1",
                proof: ["0x34"],
              })),
            };
            break;
          case "eth_maxPriorityFeePerGas":
          case "eth_getTransactionCount":
            result = "0x1";
            break;
          case "eth_estimateGas":
            result = "0x12345";
            break;
          case "eth_call": {
            const data = params[0].data as string;
            if (data.startsWith(toFunctionSelector("messageStatus(bytes32)"))) result = h(2);
            else if (data.startsWith(toFunctionSelector("refundPaid(bytes32)")))
              result = h((params[1]?.blockHash === h(44) ? settled : refunded) ? 1 : 0);
            else if (data.startsWith(toFunctionSelector("latestAcceptedHeight()")))
              result = h(latest);
            else if (data.startsWith(toFunctionSelector("readAcceptedRecord(uint64)")))
              result = encodeAbiParameters(
                parseAbiParameters("(bytes32,bytes32," + postType + "),bytes32"),
                [
                  [h(42), h(6), [BigInt("0x" + data.slice(10)), ...post.slice(1)]],
                  BigInt("0x" + data.slice(10)) === 40n ? accepted : h(52),
                ],
              );
            else {
              simulations.push(data);
              result = "0x";
            }
            break;
          }
          default:
            throw Error("unexpected RPC method " + method);
        }
        return route.fulfill({ json: { jsonrpc: "2.0", id, result } });
      });
      await installBridgeWallet(page, account);
      await page.goto("/");
      await page.locator("header").getByRole("button", { name: "Connect wallet" }).click();
      await page.getByRole("button", { name: "Bridge wallet" }).click();
      await page.getByRole("button", { name: "Activity", exact: true }).click();
      await page.getByLabel("Source transaction hash").fill(source);
      await page.getByRole("button", { name: "Import", exact: true }).click();
      await expect(page.getByText("Asset delivery failed permanently")).toBeVisible();
      await expect(page.getByText("Finalized", { exact: false })).toBeVisible();
      await page.getByRole("button", { name: "Refund principal" }).click();
      const confirm = page.getByRole("button", { name: "Confirm in wallet" });
      await expect(confirm).toBeEnabled();
      const reviewed = simulations.at(-1);
      expect(reviewed).toContain(accepted.slice(2));
      if (!replaced) {
        latest = 41;
        await confirm.click();
        await expect
          .poll(() => page.evaluate(() => sessionStorage.getItem("signedTransaction")))
          .toBe(reviewed);
        return;
      }
      accepted = h(51);
      simulations.length = 0;
      await confirm.click();
      await expect(page.getByText("Quote changed. Review the updated transaction.")).toBeVisible();
      expect(await page.evaluate(() => sessionStorage.getItem("signedTransaction"))).toBeNull();
      const replacement = simulations.at(-1);
      expect(replacement).toContain(accepted.slice(2));
      expect(simulations).not.toContain(reviewed);
      await confirm.click();
      await expect
        .poll(() => page.evaluate(() => sessionStorage.getItem("signedTransaction")))
        .toBe(replacement);
      await expect(page.getByText("Reverted transaction", { exact: true })).toBeVisible();
      await page.reload();
      await expect(page.getByText("Reverted transaction", { exact: true })).toBeVisible();
      await expect(page.getByText(h(73), { exact: true })).toBeVisible();
      await page.locator("header").getByRole("button", { name: "Connect wallet" }).click();
      await page.getByRole("button", { name: "Bridge wallet" }).click();
      await page.getByRole("button", { name: "Refund principal" }).click();
      await page.getByRole("button", { name: "Confirm in wallet" }).click();
      const paid = page.getByText("Principal refunded", { exact: true });
      const refresh = page.getByRole("button", { name: "Refresh", exact: true });
      await expect(page.getByText("Included transaction", { exact: true })).toBeVisible();
      await expect(paid).toBeHidden();
      await expect(page.getByRole("button", { name: "Refund principal" })).toBeVisible();
      // A successful receipt without a paid bit cannot settle this message.
      refunded = true;
      await refresh.click();
      await expect(paid).toBeVisible();
      await expect(page.getByText("Finality unconfirmed")).toBeVisible();
      refunded = false;
      orphaned = true;
      await refresh.click();
      await expect(page.getByText("Transaction no longer canonical").first()).toBeVisible();
      await expect(page.getByRole("button", { name: "Refund principal" })).toBeVisible();
      await expect(paid).toBeHidden();
      // Another party pays on the canonical branch. The wallet never resubmits.
      refunded = true;
      settled = true;
      await refresh.click();
      await expect(paid).toBeVisible();
      await expect(page.getByText(h(44), { exact: true })).toBeVisible();
      await expect(page.getByText(h(74), { exact: true })).toBeVisible();
      expect(await page.evaluate(() => sessionStorage.getItem("signedTransaction"))).toBe(
        replacement,
      );
      await expect(page.getByText(h(73), { exact: true })).toBeHidden();
      await page.getByText(/Previous transaction/).click();
      await expect(page.getByText(h(73), { exact: true })).toBeVisible();
      await expect(page.getByText("Transaction no longer canonical")).toHaveCount(2);
    },
  );

test("review a changed deposit behind an unchanged approval, then quote at the approval block", async ({
  page,
}) => {
  const account = addr(10),
    token = addr(50),
    commitment = h(33);
  const asset = { assetId: h(27), version: 1, symbol: "UNIT" };
  const enabled = keccak256(
    encodeAbiParameters(parseAbiParameters("bytes32,bytes32,bytes32,uint32"), [
      keccak256(toHex("METIS_ASSET_SEND_ENABLED_V1")),
      instance.domain,
      asset.assetId,
      asset.version,
    ]),
  );
  const approve = toFunctionSelector("approve(address,uint256)");
  const send = toFunctionSelector(
    "sendAsset(bytes32,uint32,uint256,address,address,bytes32,uint64)",
  );
  // Blocks 1 and 2 have zero gas price. The weight update changes only the fee version in sendAsset.
  let height = 1;
  const { receipt } = assetReceipt(vectors[0], h(73), account);
  await page.route("**/bridge-config.json", (route) =>
    route.fulfill({ json: { pairs: [{ ...config, assets: [asset] }] } }),
  );
  await page.route("**/rpc/*", (route) => {
    const { id, method, params } = route.request().postDataJSON();
    const chain = Number(route.request().url().split("/").pop());
    const fixed = { blockHash: h(90 + height), requireCanonical: true };
    let result: unknown;
    switch (method) {
      case "eth_chainId":
        result = toHex(chain);
        break;
      case "eth_getBlockByNumber":
        result =
          params[0] === "0x0"
            ? { number: "0x0", hash: h(chain), transactions: [] }
            : {
                number: toHex(height),
                hash: fixed.blockHash,
                transactions: [],
                baseFeePerGas: "0x1",
              };
        break;
      case "eth_getStorageAt":
        expect(params[2]).toEqual(fixed);
        result = params[1] === enabled ? commitment : h(0);
        break;
      case "eth_call": {
        const selector = params[0].data.slice(0, 10);
        if (selector === toFunctionSelector("decimals()")) result = h(0);
        else if (selector === approve || selector === send) result = h(1);
        else {
          if (selector !== toFunctionSelector("route(bytes32,uint32)"))
            expect(params[1]).toEqual(fixed);
          switch (selector) {
            case toFunctionSelector("sendingPaused()"):
              result = h(0);
              break;
            case toFunctionSelector("allowance(address,address)"):
              result = h(height === 3 ? 51 : 0);
              break;
            case toFunctionSelector("quoteAssetFee(bytes32,uint32)"):
              result = encodeAbiParameters(
                parseAbiParameters("bytes32,bytes32,uint64,uint256,uint64,uint64"),
                [
                  instance.domain,
                  commitment,
                  BigInt(height),
                  height === 3 ? 60545n : 545n,
                  544n,
                  height === 1 ? 50000n : 60000n,
                ],
              );
              break;
            case toFunctionSelector("route(bytes32,uint32)"):
            case toFunctionSelector("checkedRoute((bytes32,uint32,uint8,uint256,address,address))"):
              result = encodeAbiParameters(
                parseAbiParameters("bytes32,address,address,uint8,address,uint8"),
                [commitment, token, addr(7), 3, config.escrow, 1],
              );
              break;
            default:
              throw Error(selector);
          }
        }
        break;
      }
      case "eth_maxPriorityFeePerGas":
        result = "0x1";
        break;
      case "eth_estimateGas":
        result = "0x12345";
        break;
      case "eth_blockNumber":
        result = toHex(height);
        break;
      case "eth_getTransactionReceipt":
        if (params[0] === h(73)) {
          height = 3;
          result = { ...receipt, to: token, blockNumber: "0x3", blockHash: h(93), logs: [] };
        } else result = null;
        break;
      case "eth_getTransactionByHash":
        result = null;
        break;
      default:
        throw Error(method);
    }
    return route.fulfill({ json: { jsonrpc: "2.0", id, result } });
  });
  await installBridgeWallet(page, account);
  await page.goto("/");
  const button = (name: string) => page.getByRole("button", { name, exact: true });
  const signed = () => page.evaluate(() => sessionStorage.getItem("signedTransaction"));
  await button("Connect wallet").first().click();
  await button("Bridge wallet").click();
  await page.getByLabel("Amount", { exact: true }).fill("51");
  await button("Review transaction").click();
  const confirm = button("Confirm in wallet");
  await expect(confirm).toBeVisible();
  await expect(page.getByText("Approve exact amount")).toBeVisible();
  height = 2;
  await confirm.click();
  await expect(page.getByRole("alert")).toContainText("Quote changed");
  expect(await signed()).toBeNull();
  await confirm.click();
  await expect(page.getByText(/Allowance confirmed/)).toBeVisible();
  expect(await signed()).toBe(
    approve +
      encodeAbiParameters(parseAbiParameters("address,uint256"), [config.escrow, 51n]).slice(2),
  );
  await button("Review transaction").click();
  await expect(page.getByRole("dialog")).toContainText("0.000000000000060545 ETH");
  await expect(page.getByText("Approve exact amount")).toHaveCount(0);
  await confirm.click();
  await expect
    .poll(signed)
    .toBe(
      send +
        encodeAbiParameters(
          parseAbiParameters("bytes32,uint32,uint256,address,address,bytes32,uint64"),
          [asset.assetId, 1, 51n, account, account, instance.domain, 3n],
        ).slice(2),
    );
  expect(await page.evaluate(() => sessionStorage.getItem("signedValue"))).toBe(toHex(60545));
});
