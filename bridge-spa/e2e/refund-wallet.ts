// Drive the production bundle on the isolated two-chain retirement deployment.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { extname, join } from "node:path";
import { chromium, expect } from "@playwright/test";
import { privateKeyToAccount } from "viem/accounts";
import { toHex, type Hash, type LocalAccount } from "viem";
import { installLiveWallet, connect, confirm } from "./live-wallet.ts";

const [work, direction, sourceHash, id] = process.argv.slice(2);
const endpoints = JSON.parse(readFileSync(join(work, "wallet-route.json"), "utf8"));
const submission = JSON.parse(readFileSync(join(work, "sources.json"), "utf8")).el0;
const cfg = JSON.parse(
  execFileSync(
    "node",
    ["tools/bridge/site-config.mjs", work, submission, endpoints.l2RPC, "/proofs", "eth"],
    { encoding: "utf8" },
  ),
);
const pair = cfg.pairs[0],
  base = new URL("http://bridge.localhost");
const signer =
  direction === "e2m"
    ? ((await import(join(import.meta.dirname, "../../tools/bridge/accounts.mjs")))
        .deployer as LocalAccount)
    : privateKeyToAccount(toHex(3, { size: 32 }));
const browser = await chromium.launch({
  channel: process.env.BRIDGE_BROWSER_CHANNEL ?? "chromium",
});
try {
  const page = await browser.newPage({ locale: "en-US" });
  const sent = await installLiveWallet(page, pair, signer, base);
  // The archive test RPC exists only during this step. Forward reads to that exact node.
  await page.route(base.origin + "/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === "/rpc/l1" || path === "/rpc/l2") {
      const response = await route.fetch({ url: path.endsWith("l1") ? pair.l1.rpc : pair.l2.rpc });
      return route.fulfill({ response });
    }
    if (path === "/bridge-config.json")
      return route.fulfill({
        json: {
          pairs: [
            { ...pair, l1: { ...pair.l1, rpc: "/rpc/l1" }, l2: { ...pair.l2, rpc: "/rpc/l2" } },
          ],
        },
      });
    if (!/^\/(assets\/[\w.-]+)?$/.test(path)) return route.fulfill({ status: 404 });
    return route.fulfill({
      body: readFileSync(join("build/bridge-spa", path === "/" ? "index.html" : path)),
      contentType:
        { ".css": "text/css", ".woff2": "font/woff2", ".js": "text/javascript" }[extname(path)] ??
        "text/html",
    });
  });
  await page.goto(base.href);
  await connect(page);
  await page.getByRole("button", { name: "Activity", exact: true }).click();
  await page.getByLabel("Source transaction hash").fill(sourceHash);
  await page.getByLabel("Source network").selectOption(direction);
  await page.getByRole("button", { name: "Import", exact: true }).click();
  await expect(page.getByText(id, { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Refund principal" }).click({ timeout: 120000 });
  const tx = await confirm(page, sent);
  assert.equal(
    tx.to.toLowerCase(),
    (direction === "e2m" ? pair.l1 : pair.l2).dispatcher.toLowerCase(),
  );
  if (direction === "e2m")
    await expect(page.getByText("Principal refunded", { exact: true })).toBeVisible({
      timeout: 60000,
    });
  const result = { messageID: id, source: sourceHash, hash: tx.hash as Hash };
  writeFileSync(join(work, "browser-refund-" + direction + ".json"), JSON.stringify(result));
  console.log(JSON.stringify(result));
} finally {
  await browser.close();
}
