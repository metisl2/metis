import { expect, test, type Page } from "@playwright/test";
import { readFileSync } from "node:fs";
import { bridgeMessageID } from "@metisl2/sdk/bridge";
import { contracts } from "@metisl2/sdk/static-execution";
import { originABI } from "@metisl2/sdk/refund";
import {
  decodeAbiParameters,
  decodeFunctionData,
  encodeFunctionResult,
  fromRlp,
  getAddress,
  type Hex,
  encodeAbiParameters,
  concatHex,
  parseAbiParameters,
  slice,
  toFunctionSelector,
  toHex,
} from "viem";

const addr = (i: number) => toHex(i, { size: 20 });
const h = (i: number) => toHex(i, { size: 32 });
// The historical token is deliberately absent from the current list of new sends.
const originalToken = addr(71);
const legacyRoute = concatHex([h(70), h(71), h(4), h(6), h(1), h(3)]);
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
  // Both standalone vectors start at nonce 7. Append the Generic payload second
  // with the independent ABI/Keccak identity at 8 on the same Outbox.
  const followUp = "0x660dce4437b9eabb1c7687af3827963d0ce5131aa73ce08b03ca850684cb027f";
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
                mappingCommitment: vectors[0].message.mappingCommitment,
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
      ...v.event,
      topics: i === 0 ? v.event.topics : v.event.topics.with(1, followUp).with(2, h(8)),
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
      eth_call: params?.[0]?.data?.startsWith(toFunctionSelector("result(bytes32)"))
        ? concatHex([
            !delivered && params[0].data.endsWith(followUp.slice(2)) ? h(disabled ? 4 : 0) : h(1),
            h(0),
          ])
        : h(0),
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
  const checkAsset = async () => {
    await expect(page.getByText(vectors[0].messageID, { exact: true })).toBeVisible();
    await expect(
      page.getByText(getAddress(vectors[0].message.refundRecipient), { exact: true }),
    ).toBeVisible();
    await expect(page.getByText("0.00000000000000001 ETH", { exact: true })).toBeVisible();
  };
  await checkAsset();
  await page.getByLabel("Select message").selectOption(followUp);
  await expect(page.getByText(followUp, { exact: true })).toBeVisible();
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
  await expect(page.getByText(followUp, { exact: true })).toBeVisible();
  unavailable = false;
  delivered = true;
  await page.reload();
  await expect(page.getByText(followUp, { exact: true })).toBeVisible();
  await expect(page.getByText("Delivered successfully")).toBeVisible();
  await page.getByLabel("Select message").selectOption(vectors[0].messageID);
  await page.reload();
  await checkAsset();
  await expect(
    page.getByText(vectors[0].message.amount + " base units", { exact: true }),
  ).toBeVisible();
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
      case "eth_getBalance":
        result = h(10000000000);
        break;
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
        if (params[0].data === toFunctionSelector("paused()")) {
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
        } else if (params[0].data.startsWith(toFunctionSelector("quoteGeneric(uint64,uint256)"))) {
          expect(chain).toBe(config.l1.chainId);
          expect(params[0].to).toBe(config.l1.outbox);
          expect(params[1]).toEqual(fixed);
          const [gas, length] = decodeAbiParameters(
            parseAbiParameters("uint64,uint256"),
            slice(params[0].data, 4),
          );
          expect(length).toBe(3n);
          result = encodeAbiParameters(parseAbiParameters("bytes32,uint64,uint256,bool,bool"), [
            instance.domain,
            BigInt(feeVersion),
            gas + 1n,
            true,
            sendingPaused,
          ]);
        } else if (params[0].data.startsWith(toFunctionSelector("callerAddress(bytes32,address)")))
          result = h(10);
        else if (params[0].data.startsWith(toFunctionSelector("result(bytes32)")))
          result = concatHex([h(0), h(0)]);
        else result = h(0);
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
                  ...instanceMessage.event,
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
  await expect(page.getByText("Waiting for executable target code")).toBeVisible();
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
      else if (data === toFunctionSelector("paused()")) result = h(0);
      else if (data.startsWith(toFunctionSelector("quoteGeneric(uint64,uint256)"))) {
        const [, bytes] = decodeAbiParameters(parseAbiParameters("uint64,uint256"), slice(data, 4));
        expect(bytes).toBe(36n);

        quoted();
        await delayed;
        pending = true;
        result = encodeAbiParameters(parseAbiParameters("bytes32,uint64,uint256,bool,bool"), [
          instance.domain,
          1n,
          111n,
          true,
          false,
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

async function installBridgeWallet(page: Page, account: string, chainId = 1) {
  await page.addInitScript(
    ({ account, genesis, tx, retry, network }) => {
      const provider = {
        request: async ({
          method,
          params,
        }: {
          method: string;
          params?: { data: string; value: string; gas: string }[];
        }) => {
          if (method === "eth_accounts" || method === "eth_requestAccounts") return [account];
          if (method === "eth_chainId") return network;
          if (method === "eth_getBlockByNumber")
            return { number: "0x0", hash: genesis, transactions: [] };
          if (method === "eth_sendTransaction") {
            const next = sessionStorage.getItem("signedTransaction") ? retry : tx;
            sessionStorage.setItem("signedTransaction", params![0].data);
            sessionStorage.setItem("signedGas", params![0].gas);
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
    { account, genesis: h(chainId), tx: h(73), retry: h(74), network: toHex(chainId) },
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
    ...v.event,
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
    await page.route("**/assets/delivery-*.js", (route) =>
      route.fulfill({
        contentType: "text/javascript",
        body: `export const prepareExecution=async (route)=>{
         await fetch("/proof");
         return {to:route.dispatcher,data:"0x12345678",value:0n}
        };export const prepareCancellation=prepareExecution;`,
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
        case "eth_getBalance":
          result = h(10000000000);
          break;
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
          if (data.startsWith(toFunctionSelector("route(bytes32)"))) result = legacyRoute;
          else if (data.startsWith(toFunctionSelector("result(bytes32)")))
            result = concatHex([h(changed && change !== "pause" ? 4 : 0), h(0)]);
          else if (data.startsWith(toFunctionSelector("receiveRoute(bytes32,bytes32)")))
            result =
              changed && change === "retire"
                ? concatHex([h(2), h(Number(v.message.sourceNonce) + 1)])
                : concatHex([h(1), h(0)]);
          else if (data.startsWith(toFunctionSelector("paused()")))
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
    await expect(page.getByRole("dialog")).toContainText(originalToken);
    await expect(page.getByRole("dialog")).toContainText(v.message.mappingCommitment);
    confirming = true;
    await confirm.click();
    if (change === "retire") {
      await expect(page.getByText("State changed.", { exact: false })).toBeVisible();
      await button("Close").click();
      await button("Switch to Chinese").click();
      await expect(button("取消转账")).toBeVisible();
      await expect(page.getByText(/证明可用后可在源链退回本金/)).toBeVisible();
      await button("Switch to English").click();
      await button("Cancel transfer").click();
      await expect(page.getByRole("dialog")).toContainText(
        "Refund the principal on the source chain",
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
      await expect(page.getByText("No matching effect in this transaction")).toBeVisible();
      await expect(page.getByText("Result at end of block")).toBeVisible();
      await expect(page.getByText("Disabled", { exact: true })).toBeVisible();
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
      const { receipt } = assetReceipt(v, source, account);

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
          case "eth_getBalance":
            result = h(10000000000);
            break;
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
          case "eth_getLogs":
            throw Error("refund should reuse the source receipt");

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
                value: "0x2",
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
            if (data.startsWith(toFunctionSelector("route(bytes32)"))) result = legacyRoute;
            else if (data.startsWith(toFunctionSelector("result(bytes32)")))
              result = concatHex([h(2), h(0)]);
            else if (data.startsWith(toFunctionSelector("debit(bytes32)")))
              result = h((params[1]?.blockHash === h(44) ? settled : refunded) ? 2 : 1);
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
      await expect(page.getByText("Asset transfer cancelled")).toBeVisible();
      await expect(page.getByText("Finalized", { exact: false })).toBeVisible();
      await page.getByRole("button", { name: "Refund principal" }).click();
      const confirm = page.getByRole("button", { name: "Confirm in wallet" });
      await expect(confirm).toBeEnabled();
      await expect(page.getByRole("dialog")).toContainText(originalToken);
      await expect(page.getByRole("dialog")).toContainText(v.message.mappingCommitment);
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
      await expect(page.getByText("Principal at end of block").first()).toBeVisible();
      await expect(page.getByText("Debit recorded").first()).toBeVisible();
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
}) => reviewDeposit(page, false));

test("distinguish same-symbol Legacy contracts before approval and deposit", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await reviewDeposit(page, true);
});

async function reviewDeposit(page: Page, legacy: boolean) {
  const account = addr(10),
    token = addr(50),
    commitment = h(33);
  const asset = { mappingCommitment: commitment, symbol: "UNIT" };
  const assets = legacy ? [{ ...asset, mappingCommitment: h(32) }, asset] : [asset];
  const l2 = legacy ? { ...config.l2, genesisHeight: 41, fromBlock: 41 } : config.l2;

  const approve = toFunctionSelector("approve(address,uint256)");
  const send = toFunctionSelector("sendAsset((bytes32,uint256,address,address),bytes32,uint64)");
  // The first two quotes have the same price. Only the sendAsset fee version changes.
  let height = 1;
  const { receipt } = assetReceipt(vectors[0], h(73), account);
  await page.route("**/bridge-config.json", (route) =>
    route.fulfill({ json: { pairs: [{ ...config, l2, assets }] } }),
  );
  await page.route("**/rpc/*", (route) => {
    const { id, method, params } = route.request().postDataJSON();
    const chain = Number(route.request().url().split("/").pop());
    const fixed = { blockHash: h(90 + height), requireCanonical: true };
    let result: unknown;
    switch (method) {
      case "eth_getBalance":
        result = h(10000000000);
        break;
      case "eth_chainId":
        result = toHex(chain);
        break;
      case "eth_getBlockByNumber": {
        const genesis = legacy && chain === 3 ? 41 : 0;
        result =
          params[0] === toHex(genesis)
            ? { number: toHex(genesis), hash: h(chain), transactions: [] }
            : {
                number: toHex(genesis + height),
                hash: fixed.blockHash,
                transactions: [],
                baseFeePerGas: "0x1",
              };
        break;
      }
      case "eth_getStorageAt":
        throw Error("no private route slots");

      case "eth_call": {
        const selector = params[0].data.slice(0, 10);
        if (selector === toFunctionSelector("decimals()")) result = h(0);
        else if (selector === approve || selector === send) result = h(1);
        else {
          if (selector !== toFunctionSelector("route(bytes32)")) expect(params[1]).toEqual(fixed);
          switch (selector) {
            case toFunctionSelector("paused()"):
              result = h(0);
              break;
            case toFunctionSelector("allowance(address,address)"):
              result = h(height === 3 ? 51 : 0);
              break;
            case toFunctionSelector("quoteAsset((bytes32,uint256,address,address))"): {
              const fee = height === 3 ? 60545n : 545n;
              result = encodeAbiParameters(
                parseAbiParameters("bytes32,uint64,uint256,uint256,address,address,uint8,bool"),
                [instance.domain, BigInt(height), fee, fee, token, config.escrow, 1, false],
              );
              break;
            }
            case toFunctionSelector("route(bytes32)"):
              result = encodeAbiParameters(
                parseAbiParameters("address,address,uint8,uint8,uint32,uint8"),
                [
                  token,
                  addr(params[0].data.endsWith(h(32).slice(2)) ? 8 : 7),
                  legacy ? 4 : 3,
                  0,
                  1,
                  3,
                ],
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
  if (legacy) {
    const select = page.getByLabel("Asset", { exact: true });
    await expect(page.getByText(addr(8), { exact: true })).toBeVisible();
    const options = await select.locator("option").allTextContents();
    expect(new Set(options).size).toBe(2);
    await select.selectOption(commitment);
    await expect(page.getByText(addr(7), { exact: true })).toBeVisible();
    await expect(page.getByText(addr(8), { exact: true })).toHaveCount(0);
    expect(await page.evaluate(() => document.body.scrollWidth <= window.innerWidth)).toBe(true);
  }
  await page.getByLabel("Amount", { exact: true }).fill("51");
  await button("Review transaction").click();
  const confirm = button("Confirm in wallet");
  await expect(confirm).toBeVisible();
  await expect(page.getByText("Approve exact amount")).toBeVisible();
  if (legacy) await expect(page.getByRole("dialog")).toContainText(addr(7));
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
  if (legacy) await expect(page.getByRole("dialog")).toContainText(addr(7));
  await expect(page.getByText("Approve exact amount")).toHaveCount(0);
  await confirm.click();
  await expect
    .poll(signed)
    .toBe(
      send +
        encodeAbiParameters(parseAbiParameters("bytes32,uint256,address,address,bytes32,uint64"), [
          asset.mappingCommitment,
          51n,
          account,
          account,
          instance.domain,
          3n,
        ]).slice(2),
    );
  expect(await page.evaluate(() => sessionStorage.getItem("signedValue"))).toBe(toHex(60545));
}

for (const scenario of ["cancel", "reprice", "generic"] as const) {
  const cancel = scenario !== "generic";
  test(
    scenario === "reprice"
      ? "changing reviewed gas or fees requires another confirmation even within budget"
      : cancel
        ? "recipient can cancel a disabled deposit without the worker"
        : "self-funded Generic deposit uses a larger gas floor and the complete Metis estimate",
    async ({ page }) => {
      let gas = 131072n,
        priority = scenario === "reprice" ? 2n : 1n,
        price = 3n;
      const v = vectors[cancel ? 0 : 1];
      const account = getAddress(cancel ? v.message.recipient : addr(27));
      let mismatch = false;
      const source = h(72);
      const { receipt, log } = assetReceipt(v, source, account);
      const root = bridgeMessageID(v.sourceDomain, 0n, v.canonical);
      log.topics = log.topics.with(1, root).with(2, h(0));
      const simulated: Hex[] = [],
        estimated: Hex[] = [];
      await page.route("**/bridge-config.json", (route) =>
        route.fulfill({ json: { pairs: [config] } }),
      );
      await page.route("**/rpc/*", (route) => {
        const { id, method, params } = route.request().postDataJSON();
        const chain = Number(route.request().url().split("/").pop());
        let result;
        switch (method) {
          case "eth_chainId":
            result = toHex(chain);
            break;
          case "eth_getBlockByNumber":
            result = {
              number: "0x1",
              hash: params[0] === "0x0" ? h(chain) : chain === 1 ? h(13) : h(19),
              baseFeePerGas: "0x1",
              transactions: [],
            };
            break;
          case "eth_getBlockByHash":
            expect(params[0]).toBe(h(13));
            result = { number: "0x1", hash: h(13), stateRoot: h(14), transactions: [] };
            break;
          case "eth_getTransactionReceipt":
            result = params[0] === source ? receipt : null;
            break;
          case "eth_getTransactionByHash":
            result = null;
            break;
          case "eth_getBalance":
            result = h(10000000000);
            break;
          case "eth_getLogs":
            expect(chain).toBe(1);
            result = [log];
            break;
          case "eth_maxPriorityFeePerGas":
            result = toHex(priority);
            break;
          case "eth_getTransactionCount":
            result = "0x1";
            break;
          case "eth_call": {
            const data = params[0].data;
            switch (data.slice(0, 10)) {
              case toFunctionSelector("route(bytes32)"):
                expect(data.slice(10)).toBe(v.message.mappingCommitment.slice(2));
                result =
                  mismatch && chain === 1
                    ? concatHex([h(70), h(72), h(4), h(6), h(1), h(3)])
                    : legacyRoute;
                break;
              case toFunctionSelector("result(bytes32)"):
                result = concatHex([h(cancel ? 4 : 0), h(0)]);
                break;
              case toFunctionSelector("receiveRoute(bytes32,bytes32)"):
                result = concatHex([h(1), h(0)]);
                break;
              case toFunctionSelector("paused()"):
                result = h(0);
                break;
              case toFunctionSelector("isExecutableTarget(address)"):
                result = h(1);
                break;
              case toFunctionSelector("latest()"):
              case toFunctionSelector("getOrigin(bytes32)"):
                result = encodeFunctionResult({
                  abi: originABI,
                  functionName: "latest",
                  result: {
                    blockNumber: 1n,
                    timestamp: 1n,
                    blockHash: h(13),
                    stateRoot: h(14),
                    ethereumNetworkIdentity: h(2),
                    authenticationVersion: h(3),
                  },
                });
                break;
              case toFunctionSelector("identity((uint64,uint64,bytes32,bytes32,bytes32,bytes32))"):
                result = h(33);
                break;
              case toFunctionSelector("checkpoint()"):
                result = concatHex([root, h(1), h(instance.capacity)]);
                break;
              case toFunctionSelector("authenticatedRoots(uint64,bytes32)"):
                result = h(34);
                break;
              default: {
                expect(chain).toBe(3);
                expect(params[1]).toEqual({ blockHash: h(19), requireCanonical: true });
                expect(getAddress(params[0].from)).toBe(account);
                simulated.push(data);
                result = "0x";
                break;
              }
            }
            break;
          }
          case "metis_estimateTransactionFees": {
            expect(chain).toBe(3);
            expect(getAddress(params[0])).toBe(account);
            const fields = fromRlp(("0x" + params[1].slice(4)) as Hex);
            if (!Array.isArray(fields)) throw Error("expected dynamic transaction");
            expect(fields).toHaveLength(12);
            expect(fields[0]).toBe("0x03");
            expect(fields[5]).toBe(config.l2.dispatcher);
            expect(fields[6]).toBe("0x");
            estimated.push(fields[7] as Hex);
            const units = 128n + BigInt(((fields[7] as Hex).length - 2) / 2);
            const budget = gas * BigInt(fields[3] as Hex);
            const da = price * units;
            result = {
              parentBlockId: h(44),
              height: "0x12",
              executionTime: "0x3",
              estimatedOpenTime: "0x2",
              productionSource: "validator",
              coinbase: addr(33),
              protocolVersion: "0x1",
              gas: toHex(gas),
              executionFeeBudget: toHex(budget),
              daGasUsed: toHex(units),
              daGasPrice: toHex(price),
              daFee: scenario === "cancel" && estimated.length === 2 ? "0x0" : toHex(da),
              estimatedTotalNetworkFee: toHex(budget + da),
              requiredBalance: toHex(budget + da),
            };
            break;
          }
          default:
            throw Error(method);
        }
        return route.fulfill({ json: { id, jsonrpc: "2.0", result } });
      });
      await installBridgeWallet(page, account, 3);
      await page.goto("/");
      const button = (name: string) => page.getByRole("button", { name, exact: true });
      await page.locator("header").getByRole("button", { name: "Connect wallet" }).click();
      await button("Bridge wallet").click();
      await button("Activity").click();
      await page.getByLabel("Source network").selectOption("e2m");
      await page.getByLabel("Source transaction hash").fill(source);
      await button("Import").click();
      if (cancel) {
        await expect(page.getByText("This message is disabled")).toBeVisible();
        await expect(button("Execute on Metis")).toHaveCount(0);
        await button("Review cancellation").click();
        await button("Cancel transfer").click();
      } else {
        await page.getByLabel("Gas floor for this attempt").fill("700000");
        await button("Execute on Metis").click();
      }
      const dialog = page.getByRole("dialog");
      await expect(dialog).toContainText("Estimated DA fee");
      await expect(dialog).not.toContainText("Bridge service fee");
      if (cancel) {
        await expect(dialog).toContainText("Delivery may win the race");
        await expect(dialog).toContainText(getAddress(v.message.refundRecipient));
        await expect(dialog).toContainText(originalToken);
        await expect(dialog).toContainText(v.message.mappingCommitment);
      }
      const signed = () => page.evaluate(() => sessionStorage.getItem("signedTransaction"));
      if (scenario === "reprice") {
        await expect(dialog).toContainText("131072");
        await expect(dialog).toContainText("0.000000000000393216 METIS");
        // Raise the limit with an unchanged budget, then lower each cost independently.
        for (const [limit, tip, unitPrice, displayed] of [
          [196608n, 1n, 3n, "196608"],
          [122880n, 1n, 3n, "122880"],
          [122880n, 1n, 2n, "0.000000000000001416 METIS"],
          [122880n, 1n, 4n, "0.000000000000002832 METIS"],
          [122880n, 2n, 4n, "0.00000000000036864 METIS"],
          [122880n, 1n, 4n, "0.00000000000024576 METIS"],
        ] as const) {
          gas = limit;
          priority = tip;
          price = unitPrice;
          await button("Confirm in wallet").click();
          await expect(dialog).toContainText(displayed);
          await expect(dialog.getByRole("alert")).toContainText("Quote changed");
          expect(await signed()).toBeNull();
        }
      } else if (cancel) {
        // Only the second estimate understates DA. No wallet submission is allowed.
        await button("Confirm in wallet").click();
        await expect(dialog.getByRole("alert")).toBeVisible();
        expect(await signed()).toBeNull();
        await button("Retry simulation").click();
        await expect(dialog).toContainText(originalToken);
        mismatch = true;
        await button("Confirm in wallet").click();
        await expect(dialog.getByRole("alert")).toBeVisible();
        expect(await signed()).toBeNull();
        mismatch = false;
        await button("Retry simulation").click();
      } else {
        await expect(dialog).toContainText("Forwarded gas");
        await expect(dialog).toContainText("700000");
      }
      await button("Confirm in wallet").click();
      await expect.poll(signed).not.toBeNull();
      expect(await page.evaluate(() => sessionStorage.getItem("signedGas"))).toBe(toHex(gas));
      const data = (await signed()) as Hex;
      expect(simulated).toContain(data);
      expect(estimated).toEqual(Array(scenario === "reprice" ? 8 : cancel ? 5 : 2).fill(data));
      const call = decodeFunctionData({ abi: contracts, data });
      expect(call.functionName).toBe(cancel ? "cancelAsset" : "executeMessages");
      if (call.functionName === "executeMessages")
        expect(call.args.slice(1)).toEqual([700000n, true]);
      const part =
        call.functionName === "executeMessages"
          ? call.args[0][0]
          : call.functionName === "cancelAsset"
            ? call.args[0]
            : undefined;
      expect(part).toMatchObject({
        rootCount: 1n,
        startNonce: 0n,
        rootProof: "0x",
        messages: [{ payload: v.payload }],
      });
    },
  );
}
