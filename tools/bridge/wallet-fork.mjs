// Run a wallet acceptance check on the archive state preceding the original payment.
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";
export async function withWalletFork(archive, block, chainID, check) {
  const fork = spawn(
    "anvil",
    [
      "--host",
      "127.0.0.1",
      "--port",
      "0",
      "--fork-url",
      archive,
      "--fork-block-number",
      String(block),
      "--chain-id",
      String(chainID),
      "--hardfork",
      "amsterdam",
      "--no-storage-caching",
    ],
    { stdio: ["ignore", "pipe", "inherit"] },
  );
  const scratch = mkdtempSync(join(tmpdir(), "metis-wallet-"));
  try {
    const lines = createInterface({ input: fork.stdout });
    let rpc;
    for await (const line of lines) {
      if (line.startsWith("Listening on ")) {
        rpc = "http://" + line.slice("Listening on ".length);
        break;
      }
    }
    if (!rpc) throw Error("archive fork did not start");
    return await check(rpc, scratch);
  } finally {
    fork.kill();
    rmSync(scratch, { recursive: true, force: true });
  }
}
