import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { prepare } from "./network.mjs";

for (const handover of [false, true]) {
  const scenario = handover ? "Validator handover" : "Sequencer index change";
  test("single-Gateway restart preserves the topology after " + scenario, (t) => {
    const root = mkdtempSync(join(tmpdir(), "metis-devnet-"));
    t.after(() => rmSync(root, { recursive: true, force: true }));
    mkdirSync(join(root, "source"));
    writeFileSync(join(root, "source", "commitments.json"), "{}");
    const Gateways = ["/ip4/127.0.0.1/udp/26100/quic-v1/p2p/relay-a"];
    const configs = {
      "relay-a": { AdminPort: 26102 },
      validator: { AdminPort: 26104, Gateways },
      "sequencer-a": { AdminPort: 26105, Gateways, Index: handover ? 0 : 1 },
      ...(handover
        ? { "validator-next": { AdminPort: 26106, Gateways } }
        : { "sequencer-b": { AdminPort: 26106, Gateways, Index: 0 } }),
    };
    for (const [name, config] of Object.entries(configs)) {
      mkdirSync(join(root, name));
      writeFileSync(join(root, name, "network.json"), JSON.stringify(config));
    }

    prepare(root);
    assert.equal(existsSync(join(root, "relay-b")), false);
    for (const [name, config] of Object.entries(configs)) {
      assert.deepEqual(JSON.parse(readFileSync(join(root, name, "network.json"))), config);
    }
    const cli = fileURLToPath(new URL("./network.mjs", import.meta.url));
    const status = execFileSync(process.execPath, [cli, "status", "--dir", root], {
      encoding: "utf8",
    });
    assert.deepEqual(
      status.trim().split("\n"),
      Object.keys(configs).map((name) => name + " stopped"),
    );
  });
}
