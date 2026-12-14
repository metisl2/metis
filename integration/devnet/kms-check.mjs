import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { api, nodes, prepare, start, stop, waitFor } from "../../tools/devnet/network.mjs";

const image = "ghcr.io/islishude/rustack:v0.0.2";
const run = (command, args) =>
  execFileSync(command, args, { encoding: "utf8", timeout: 30_000 }).trim();
const root = mkdtempSync(join(tmpdir(), "metis-kms-devnet-"));
const source = join(root, "source");
const readJSON = (path) => JSON.parse(readFileSync(path, "utf8"));
const members = [...nodes, "archive"];
let container;
try {
  container = run("docker", [
    "run",
    "-d",
    "--rm",
    "-e",
    "SERVICES=kms",
    "-p",
    "127.0.0.1::4566",
    image,
  ]);
  const endpoint = "http://" + run("docker", ["port", container, "4566/tcp"]);
  await waitFor(async () => {
    const response = await fetch(endpoint + "/_health/ready", {
      signal: AbortSignal.timeout(1000),
    });
    return response.ok && (await response.json()).ready;
  }, "Rustack KMS readiness");
  delete process.env.AWS_PROFILE;
  delete process.env.AWS_DEFAULT_PROFILE;
  Object.assign(process.env, {
    AWS_ACCESS_KEY_ID: "test",
    AWS_SECRET_ACCESS_KEY: "test",
    AWS_SESSION_TOKEN: "",
    AWS_REGION: "us-east-1",
    AWS_DEFAULT_REGION: "us-east-1",
    AWS_CONFIG_FILE: "/dev/null",
    AWS_SHARED_CREDENTIALS_FILE: "/dev/null",
    AWS_IGNORE_CONFIGURED_ENDPOINT_URLS: "false",
    AWS_ENDPOINT_URL_KMS: endpoint,
    AWS_PAGER: "",
  });
  execFileSync("build/metis-devnet", ["manifest", "--network", source]);
  const manifestPath = join(source, "manifest.json");
  const manifest = readJSON(manifestPath);
  const operators = new Map();
  for (const [name, role, roleFlags] of [
    ["validator", manifest.Validator, ["--role", "validator"]],
    ["sequencer-a", manifest.Sequencers[0], ["--role", "sequencer", "--index", "0"]],
    ["sequencer-b", manifest.Sequencers[1], ["--role", "sequencer", "--index", "1"]],
  ]) {
    const arn = run("aws", [
      "--endpoint-url",
      endpoint,
      "kms",
      "create-key",
      "--key-spec",
      "ML_DSA_65",
      "--key-usage",
      "SIGN_VERIFY",
      "--query",
      "KeyMetadata.Arn",
      "--output",
      "text",
    ]);
    const flags = ["--instance", manifest.Instance, "--kms-key-arn", arn];
    const key = JSON.parse(run("build/metis-key", ["native", "public", ...flags]));
    const proofFlags = [...roleFlags, "--beneficiary", role.Beneficiary];
    if (role.Owner) proofFlags.push("--owner", role.Owner);
    role.Algorithm = key.Algorithm;
    role.Key = key.PublicKey;
    role.ProofOfPossession = run("build/metis-key", [
      "native",
      "genesis-proof",
      ...flags,
      ...proofFlags,
    ]);
    operators.set(name, { Algorithm: key.Algorithm, PublicKey: key.PublicKey, KMSKeyARN: arn });
  }
  assert.equal(new Set([...operators.values()].map((op) => op.PublicKey)).size, operators.size);
  writeFileSync(manifestPath, JSON.stringify(manifest));
  prepare(root, process.argv[2] ?? 26700, true);
  for (const [name, operator] of operators) {
    const directory = join(root, name);
    const path = join(directory, "operator.json");
    const { KeyFile, PasswordFile } = readJSON(path);
    rmSync(join(directory, KeyFile));
    rmSync(join(directory, PasswordFile));
    writeFileSync(path, JSON.stringify(operator));
  }

  for (const name of ["relay-a", "relay-b", "sequencer-a", "sequencer-b", "validator"]) {
    await start(root, name);
  }
  const at = (name, h) => api(root, name, "/archive/" + h);
  const head = await waitFor(async () => {
    const current = await api(root, "validator", "/head");
    return current.E > 0 && current;
  }, "first KMS-signed NORMAL");
  assert.equal(readJSON(join(root, "archive", "network.json")).History.Mode, "archive");
  await start(root, "archive", source, 0);
  await waitFor(async () => (await api(root, "archive", "/head")).H >= head.H, "Archive replay");

  let normals = 0;
  let previousExecution = 0;
  for (let h = 1; h <= head.H; h++) {
    const [producer, archive] = await Promise.all([at("validator", h), at("archive", h)]);
    assert.deepEqual(archive.Head, producer.Head);
    assert.ok(producer.Record, "missing signed record");
    assert.equal(archive.Record, producer.Record);
    if (producer.Head.E === previousExecution + 1) normals++;
    previousExecution = producer.Head.E;
  }
  assert.ok(normals > 0, "NORMAL must advance execution");
  console.log(JSON.stringify({ kmsOperators: [...operators.keys()], normals, commonHead: head }));
} catch (error) {
  for (const name of members) {
    try {
      console.error(
        name +
          "\n" +
          readFileSync(join(root, name, "node.log"), "utf8")
            .split("\n")
            .slice(-12)
            .join("\n"),
      );
    } catch (logError) {
      if (logError.code !== "ENOENT") throw logError;
    }
  }
  throw error;
} finally {
  try {
    await Promise.all(members.map((name) => stop(root, name)));
  } finally {
    if (container) run("docker", ["stop", container]);
    rmSync(root, { recursive: true, force: true });
  }
}
