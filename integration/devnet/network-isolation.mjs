import { freshNetworkFiles } from "../../tools/genesis/package.mjs";
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { api, exportHistory, prepare, start, stop, waitFor } from "../../tools/devnet/network.mjs";

const work = mkdtempSync(join(tmpdir(), "metis-network-isolation-"));
const roots = [join(work, "a"), join(work, "b")];
const members = [
  "relay-a",
  "relay-b",
  "archive",
  "sequencer-a",
  "sequencer-b",
  "validator",
  "full",
];
const network = (root) => join(root, "source");
const read = (root, name) => JSON.parse(readFileSync(join(network(root), name), "utf8"));
try {
  for (const [i, root] of roots.entries()) {
    prepare(root, 26500 + 20 * i, true);
    for (const name of members) await start(root, name, network(root), 0);
  }
  const manifests = roots.map((root) => read(root, "manifest.json"));
  assert.equal(manifests[0].ChainID, manifests[1].ChainID);
  assert.equal(manifests[0].ExecutionProfileID, manifests[1].ExecutionProfileID);
  assert.notEqual(manifests[0].Instance, manifests[1].Instance);
  const genesis = roots.map((root) => read(root, "commitments.json"));
  assert.notEqual(genesis[0].GenesisBlockID, genesis[1].GenesisBlockID);
  const heads = [];
  for (const [i, root] of roots.entries()) {
    await Promise.all(
      ["full", "archive"].map((name) =>
        waitFor(async () => (await api(root, name, "/head")).H >= 2, name + " same-network replay"),
      ),
    );
    const full = (await api(root, "full", "/archive/2")).Head;
    assert.deepEqual(full, (await api(root, "archive", "/archive/2")).Head);
    heads.push(full);
    await stop(root, "full");
    const check = (bundle) =>
      spawnSync(
        "build/metis-node",
        ["db", "verify", "--datadir", join(root, "full"), "--network", bundle],
        { encoding: "utf8" },
      );
    const wrong = check(network(roots[1 - i]));
    assert.notEqual(wrong.status, 0);
    assert.match(wrong.stderr, /genesis commitments differ/);
    prepare(root, 26500 + 20 * i, true);
    await start(root, "full", network(root), 0);
    assert.deepEqual(read(root, "manifest.json"), manifests[i]);
    assert.deepEqual(read(root, "commitments.json"), genesis[i]);
    assert.deepEqual((await api(root, "full", "/archive/2")).Head, full);
  }
  assert.notEqual(heads[0].BlockID, heads[1].BlockID);
  const archives = roots.map((root) => join(root, "export"));
  await Promise.all(roots.map((root, i) => exportHistory(root, "archive", 2, archives[i])));
  const rejected = join(work, "wrong-export");
  await assert.rejects(
    exportHistory(roots[0], "archive", 2, rejected, network(roots[1])),
    /archive node Genesis differs from selected network/,
  );
  assert.equal(existsSync(rejected), false);
  const replay = (bundle, history, dir) =>
    execFileSync(
      "go",
      [
        "run",
        "./cmd/metis-node",
        "replay",
        "signed",
        "--network",
        bundle,
        "--records",
        history,
        "--datadir",
        dir,
        "--through",
        "2",
        "--expected-head",
        join(history, "head.json"),
      ],
      { stdio: "pipe" },
    );
  for (const [i, archive] of archives.entries()) {
    assert.deepEqual(JSON.parse(replay(archive, archive, join(roots[i], "offline"))), heads[i]);
  }
  assert.throws(
    () => replay(archives[0], archives[1], join(work, "wrong-replay")),
    (error) => /replay height 1: invalid witness parent/.test(error.stderr.toString()),
  );
  execFileSync(
    "cargo",
    [
      "test",
      "--locked",
      "-p",
      "metis-execution-stf",
      "--test",
      "normal",
      "isolated_networks",
      "--",
      "--ignored",
    ],
    { stdio: "inherit", env: { ...process.env, METIS_ISOLATION_RUN: work } },
  );
  const mixed = join(work, "mixed");
  mkdirSync(mixed);
  for (const file of freshNetworkFiles(network(roots[0])))
    copyFileSync(join(network(roots[file === "manifest.json" ? 1 : 0]), file), join(mixed, file));
  assert.throws(
    () =>
      execFileSync("build/metis-node", ["init", "--network", mixed, "--datadir", mixed], {
        stdio: "pipe",
      }),
    /expected genesis commitments differ/,
  );
  console.log(JSON.stringify({ chainID: manifests[0].ChainID, networks: 2, replayedHeight: 2 }));
} finally {
  await Promise.all(roots.flatMap((root) => members.map((name) => stop(root, name))));
  rmSync(work, { recursive: true, force: true });
}
