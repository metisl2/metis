// Exercise the packaged commands, including group and parse error exit statuses.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  copyFileSync,
  existsSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const tx = {
  init: null,
  status: null,
  report: null,
  reconcile: null,
  rebroadcast: null,
  replace: null,
  "resume-signing": null,
};

const tree = {
  "metis-node": {
    init: null,
    config: { check: null },
    run: null,
    status: null,
    version: null,
    "key-reveal": { fee: null, admission: null },
    genesis: {
      generate: null,
      build: null,
      authenticate: null,
      inspect: { records: null, "code-hashes": null, "protocol-schedule": null },
      "publish-migration": null,
    },
    replay: { signed: null, finalized: null, safe: null },
    snapshot: { export: null, import: null },
    history: {
      "prune-witnesses": null,
      "prune-signatures": null,
      "restore-source": null,
      "restore-candidate": null,
      l1: { import: null, export: null, verify: null, repair: null, offer: null },
    },
    proof: { verify: null, import: null },
    db: { verify: null },
  },
  "metis-da": {
    run: null,
    builder: { run: null, build: null },
    publisher: { publish: null, enqueue: null, run: null },
    tx,
    archive: { serve: null, "fetch-blob": null },
    inputs: { export: null, repair: null, pin: null, unpin: null, release: null },
    settlement: {
      "verify-registration": null,
      publications: { collect: null, verify: null },
      checkpoint: { build: null, verify: null, "verify-accepted": null, "verify-block": null },
    },
  },
  "metis-key": { generate: null, native: { public: null, reveal: null, "genesis-proof": null } },
  "metis-executor": {
    run: null,
    status: null,
    index: { metis: null, ethereum: null, message: null },
    publication: { publish: null, rebuild: null },
    proof: { open: null, applied: null },
    tx: { ...tx, cancel: null },
    "refund-candidate": null,
    reserve: { list: null, recover: null },
  },
};

function execute(binary, args, failure, failureCode = 1, failureOutput = "") {
  const result = spawnSync("build/" + binary, args, { encoding: "utf8" });
  if (result.error) throw result.error;
  const path = [binary, ...args].join(" ");
  if (failure) {
    assert.equal(result.status, failureCode, path);
    assert.match(result.stderr, failure, path);
    assert.equal(result.stdout, failureOutput, path);
  } else {
    assert.equal(result.status, 0, path + "\n" + result.stderr);
    assert.equal(result.stderr, "", path);
  }
  return result.stdout;
}

function check(binary, path, children) {
  const help = execute(binary, [...path, "--help"]);
  assert.match(help, /^Usage:/m, path.join(" "));
  if (children === null) {
    execute(binary, [...path, "--invalid-option"], /unknown flag/);
    return;
  }
  const listed =
    help
      .split("Available Commands:\n")[1]
      ?.split("\n\n")[0]
      .split("\n")
      .map((line) => line.trim().split(/\s+/)[0])
      .filter((name) => name !== "help") ?? [];
  assert.deepEqual(listed.sort(), Object.keys(children).sort(), [binary, ...path].join(" "));
  execute(binary, path, /subcommand is required/);
  execute(binary, [...path, "invalid-command"], /unknown command/);
  for (const [name, subcommands] of Object.entries(children)) {
    check(binary, [...path, name], subcommands);
  }
}

for (const [binary, commands] of Object.entries(tree)) check(binary, [], commands);
execute("metis-node", ["key-reveal", "fee", "--sequence", "1"], /required.*rpc/);
execute("metis-node", ["key-reveal", "fee", "--sequence", "1", "--rpc="], /nonempty --rpc/);
execute(
  "metis-node",
  ["key-reveal", "fee", "--rpc", "absent", "--sequence", "0"],
  /positive Hub sequence/,
);
execute(
  "metis-node",
  ["key-reveal", "admission", "--rpc", "absent", "--applicant", "bad"],
  /invalid applicant address/,
);
execute("metis-node", ["init", "--network", "absent"], /required.*datadir/);
execute("metis-node", ["init", "--network", "absent", "--datadir="], /nonempty --datadir/);
execute("metis-node", ["db", "verify", "--network", "absent", "--datadir="], /nonempty --datadir/);
execute("metis-node", ["replay", "signed"], /required.*records/);
execute(
  "metis-node",
  [
    "replay",
    "signed",
    "--network",
    "n",
    "--datadir",
    "d",
    "--records",
    "r",
    "--through",
    "1",
    "--batch",
    "b",
  ],
  /none of the others can be/,
);
execute(
  "metis-node",
  [
    "replay",
    "finalized",
    "--network",
    "n",
    "--datadir",
    "d",
    "--route",
    "r",
    "--accepted-id",
    "0x" + "11".repeat(32),
    "--through",
    "1",
    "--l1-evidence",
    "e",
    "--history",
    "h",
  ],
  /at least one of the flags/,
);
for (const flag of ["--datadir", "--resume", "--snapshot-datadir"]) {
  execute("metis-node", ["replay", "safe", flag], /unknown flag/);
}
for (const mode of ["safe", "finalized"]) {
  const args = [
    "replay",
    mode,
    "--network",
    "absent",
    "--route",
    "r",
    "--l1-references",
    "l1",
    "--accepted-id",
    "0x" + "11".repeat(32),
    "--through",
    "1",
    "--history=",
  ];
  if (mode === "finalized") args.push("--datadir", "d", "--l1-evidence", "e");
  execute("metis-node", args, /nonempty .*--history/);
}
execute("metis-node", ["history", "prune-signatures", "--from", "1"], /unknown flag/);
execute("metis-node", ["history", "prune-signatures", "--datadir="], /--datadir is required/);
execute("metis-node", ["history", "restore-candidate", "--datadir", "d"], /required.*height/);
execute("metis-da", ["inputs", "repair", "bad", "--archive", "d"], /required.*height/);
execute("metis-node", ["history", "restore-source", "--datadir", "d"], /required.*height/);
execute(
  "metis-node",
  ["history", "restore-source", "--datadir=d", "--network=n", "--history=h", "--height=0"],
  /positive height/,
);
const publish = [
  "publication",
  "publish",
  "--db",
  "index",
  "--height",
  "1",
  "--stage",
  "stage",
  "--manifest",
  "absent-manifest.json",
  "--network",
  "network",
];
execute("metis-executor", publish, /required.*origin-bucket/);
execute("metis-executor", [...publish, "--origin-bucket", "proofs"], /open absent-manifest.json/);
execute(
  "metis-executor",
  [
    "proof",
    "open",
    "--network",
    "n",
    "--route=",
    "--origin",
    "http://localhost",
    "--ref",
    "r",
    "--source-domain",
    "domain",
    "--nonce",
    "0",
  ],
  /network and route must both be nonempty/,
);
execute("metis-node", ["proof", "verify", "c", "j", "a", "--network", "n"], /must all be set/);
execute(
  "metis-node",
  ["proof", "verify", "c", "j", "a", "--network=", "--datadir="],
  /nonempty --datadir and --network must be provided together/,
);
execute("metis-node", ["proof", "import", "c", "j", "a"], /required.*datadir/);
execute("metis-da", ["run"], /required.*config/);
execute("metis-da", ["builder", "build", "--node", "n"], /unknown flag/);
execute("metis-da", ["publisher", "publish", "b", "--archive", "a"], /unknown flag/);
execute(
  "metis-da",
  ["publisher", "publish", "b", "--config", "publisher.json", "--group", "0"],
  /required.*permission/,
);
const publication = [
  "publisher",
  "publish",
  "0x" + "12".repeat(32),
  "--config",
  "publisher.json",
  "--permission",
  "permit.json",
];
const enqueue = ["publisher", "enqueue", ...publication.slice(2, 5)];
execute("metis-da", enqueue, /required.*group/);
execute("metis-da", [...enqueue, "--all"], /unknown flag/);
execute("metis-da", [...enqueue, "--group", "43"], /0\.\.42/);
for (const args of [enqueue, publication])
  execute("metis-da", [...args, "--group", "-1"], /invalid argument/);
execute("metis-da", publication, /at least one/);
execute("metis-da", [...publication, "--all=false"], /specify --all/);
execute(
  "metis-da",
  [...publication, "--group", "0", "--timeout", "0s"],
  /timeout must be positive/,
);
execute("metis-da", [...publication, "--group", "43"], /specify --all/);
execute("metis-da", [...publication, "--all", "--group", "0"], /none of the others can be/);
for (const flag of ["--index", "--count"])
  execute("metis-da", [...publication, flag, "1"], /unknown flag/);
execute("metis-da", [...publication, "--all", "--timeout", "0s"], /timeout must be positive/);
for (const binary of ["metis-da", "metis-executor"]) {
  execute(binary, ["tx", "status"], /required.*status-file/);
  execute(binary, ["tx", "report", "--config", "account.json"], /required.*nonce/);
}
execute("metis-da", ["archive", "serve", "--network", "n"], /unknown flag/);
execute(
  "metis-da",
  ["inputs", "export", "batch", "--datadir=", "--archive", "db", "--network", "n", "--route", "r"],
  /nonempty .*--datadir/,
);
for (const count of [2, 64]) {
  execute(
    "metis-da",
    ["inputs", "export", ...Array(count).fill("batch")],
    /required.*archive.*datadir/,
  );
}
execute(
  "metis-da",
  ["inputs", "export", ...Array(65).fill("batch")],
  /between 1 and 64.*received 65/,
);
execute("metis-key", ["native", "public", "--instance", "n"], /at least one of the flags/);
execute(
  "metis-da",
  ["settlement", "verify-registration", "--work", "absent"],
  /required.*accepted-id.*checkpoint-id/,
);
execute("metis-executor", ["index", "ethereum", "--through", "1"], /unknown flag/);
execute("metis-executor", ["index", "message"], /db and a 32-byte message-id required/);
execute(
  "metis-executor",
  ["index", "message", "--db", "absent", "--message-id", "0x01"],
  /32-byte message-id/,
);
execute("metis-executor", ["proof", "applied"], /required.*db/);
const finalizedHelp = execute("metis-node", ["replay", "finalized", "--help"]);
assert.match(finalizedHelp, /--native-records/);
assert.match(finalizedHelp, /at least one of --archive-config and --l1-references/);
assert.match(finalizedHelp, /Required flags\n.*--datadir/);
const checkpointHelp = execute("metis-da", ["settlement", "checkpoint", "verify", "--help"]);
assert.match(
  checkpointHelp,
  /Required flags\n.*--checkpoint-id.*--ethereum-genesis-hash.*--history-version.*--registration/,
);
assert.match(execute("metis-da", ["publisher", "publish", "--help"]), /S3 write access/);
assert.match(
  execute("metis-node", ["snapshot", "export", "--help"]),
  /Specify the closed node directory with --datadir/,
);
assert.match(
  execute("metis-key", ["native", "public", "--help"]),
  /--key-file and --password-file .* or --kms-key-arn/,
);
const batch = mkdtempSync(join(tmpdir(), "metis-cli-batch-"));
try {
  const dir = join(batch, "observer");
  const checkConfig = [
    "config",
    "check",
    "--datadir",
    dir,
    "--network",
    "spec/genesis",
    "--listen",
    "/ip4/127.0.0.1/udp/0/quic-v1",
    "--history.mode",
    "archive",
  ];
  const report = JSON.parse(execute("metis-node", checkConfig));
  assert.equal(report.Role, "observer");
  assert.equal(report.History.Mode, "archive");
  assert.equal(report.History.Witness, 0);
  assert.equal(report.History.HistoryWitness, 0);
  assert.equal(report.RPC.IPC, true);
  execute("metis-node", [...checkConfig, "--history.state=1"], /archive history mode/);
  execute("metis-node", [...checkConfig, "--history.l1-witness=1"], /archive history mode/);
  const full = JSON.parse(
    execute("metis-node", [...checkConfig.slice(0, -1), "full", "--history.l1-witness=3"]),
  );
  assert.equal(full.History.HistoryWitness, 3);
  assert.equal(full.History.Witness, 1024);
  assert.equal(existsSync(dir), false);

  const fixture = "spec/testvectors/da/segment";
  const vector = JSON.parse(readFileSync(join(fixture, "manifest.json")));
  const manifest = join(batch, "manifest.json");
  const blob = join(batch, "0.blob");
  const destination = join(batch, "data");
  writeFileSync(manifest, JSON.stringify(vector.Manifest));
  writeFileSync(join(batch, "blob-hashes.json"), JSON.stringify(vector.BlobVersionedHashes));
  const args = [
    "replay",
    "signed",
    "--network",
    "spec/genesis",
    "--batch",
    batch,
    "--datadir",
    destination,
    "--records",
    "",
  ];
  writeFileSync(blob, "");
  execute("metis-node", args, /blob/i, 3, "0\n");
  copyFileSync(join(fixture, "blob.bin"), blob);
  execute("metis-node", args, /SIGNATURE_AUTH_PENDING/, 2);
  assert.equal(existsSync(join(destination, "genesis")), false);
} finally {
  rmSync(batch, { recursive: true, force: true });
}
console.log("Four production command trees, help, and invalid inputs verified");
