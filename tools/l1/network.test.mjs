import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { toHex } from "viem";
import { checkReference } from "../genesis/reference.mjs";

const invoke = promisify(execFile);
const cwd = fileURLToPath(new URL("../..", import.meta.url));

function fixture(t) {
  const work = mkdtempSync(join(tmpdir(), "metis-l1-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  return work;
}

test("reject delayed forks, single wallets and missing signing histories before starting a validator", async (t) => {
  const work = fixture(t);
  const write = (name, data) => writeFileSync(join(work, name), data);
  // Only allow read-only project and volume queries. Every other Docker
  // invocation would be an attempt to import keys or start a service.
  writeFileSync(
    join(work, "docker"),
    `#!/bin/sh
case "$*" in
  "compose -f tools/l1/compose.yaml config --format json") echo '{"name":"dual"}' ;;
  "volume inspect "*) exit 1 ;;
  *) touch "$METIS_L1_DATA/started"; exit 33 ;;
esac
`,
    { mode: 0o700 },
  );
  const up = (preset = "minimal") =>
    invoke("bash", ["tools/l1/up.sh"], {
      cwd,
      env: {
        ...process.env,
        PATH: work + ":" + process.env.PATH,
        METIS_L1_DATA: work,
        L1_PRESET: preset,
      },
    });
  await assert.rejects(up("mainnet"), /minimal only/);
  for (const dir of ["consensus", "execution"])
    mkdirSync(join(work, "network", dir), { recursive: true });
  write("network/consensus/genesis.ssz", "fixture");
  write("network/consensus/config.yaml", 'PRESET_BASE: "minimal"\nGLOAS_FORK_EPOCH: 0\n');
  const genesis = (amsterdamTime) =>
    write(
      "network/execution/genesis.json",
      JSON.stringify({ config: { amsterdamTime, osakaTime: 0 } }),
    );
  genesis(1);
  await assert.rejects(up(), /minimal Gloas\/Amsterdam genesis/);
  genesis(0);
  write("wallet-imported", "");
  await assert.rejects(up(), /fresh data directory and Compose project/);
  rmSync(join(work, "wallet-imported"));
  write("validator-keys.json", "{}");
  write("compose-project", "different");
  await assert.rejects(up(), /original Compose project/);
  write("compose-project", "dual");
  await assert.rejects(up(), /Missing validator signing history/);
  assert(!existsSync(join(work, "started")));
});

test("bind both reference roots and heights to the authenticated anchor", () => {
  const anchor = {
    Finality: toHex(1, { size: 32 }),
    BeaconSlot: 16,
    Execution: toHex(2, { size: 32 }),
    Number: 6,
  };
  const header = {
    finalized: true,
    execution_optimistic: false,
    data: { canonical: true, root: anchor.Finality, header: { message: { slot: "16" } } },
  };
  const execution = { hash: anchor.Execution, number: "0x6" };
  checkReference(anchor, header, execution);
  assert.throws(
    () => checkReference(anchor, header, { ...execution, number: "0x7" }),
    /execution height/,
  );
  assert.throws(
    () => checkReference(anchor, header, { ...execution, hash: anchor.Finality }),
    /execution hash/,
  );
  assert.throws(() => checkReference(anchor, { ...header, execution_optimistic: true }, execution));
  header.data.root = anchor.Execution;
  assert.throws(() => checkReference(anchor, header, execution), /Beacon root/);
});

test("wait for a finalized reward epoch and only count post-genesis proposals", async (t) => {
  const work = fixture(t);
  const voters = ["0", "1"];
  const rewardEpochs = [];
  const proposals = [];
  let requests = 0;
  const server = createServer((req, res) => {
    const send = (data) =>
      res.end(JSON.stringify({ data, finalized: true, execution_optimistic: false }));
    const key = req.url.split("/").at(-1);
    if (key === "spec") return send({ SLOTS_PER_EPOCH: "8", SECONDS_PER_SLOT: "1" });
    if (key === "validators")
      return send(voters.map((index) => ({ index, validator: { pubkey: index } })));
    if (req.method === "POST") {
      rewardEpochs.push(key);
      return send({
        total_rewards: voters.map((validator_index) => ({
          validator_index,
          source: "1",
          target: "1",
        })),
      });
    }
    if (key === "finalized") {
      const slot = ++requests <= 2 ? "16" : "24";
      return send({ root: "root" + slot, header: { message: { slot } } });
    }
    if (key.startsWith("root")) return send({ root: key, canonical: true });
    proposals.push(Number(key));
    return send({
      canonical: true,
      header: { message: { proposer_index: voters[Number(key) % 2] } },
    });
  });
  await new Promise((ready) => server.listen(0, "127.0.0.1", ready));
  t.after(() => server[Symbol.asyncDispose]());
  const url = "http://127.0.0.1:" + server.address().port;
  writeFileSync(join(work, "sources.json"), JSON.stringify({ bn0: url + "/a", bn1: url + "/b" }));
  writeFileSync(
    join(work, "validator-keys.json"),
    JSON.stringify({ prysm: ["0"], lighthouse: ["1"] }),
  );
  const { stdout } = await invoke(process.execPath, ["tools/l1/check-duties.mjs", work], {
    cwd,
    timeout: 10_000,
  });
  assert.deepEqual(rewardEpochs, ["1"]);
  assert.equal(Math.min(...proposals), 8);
  assert.match(stdout, /proposed: 9/);
  assert.match(stdout, /proposed: 8/);
});

test("bridge shutdown stops the project and reports a failed Beacon capture", async (t) => {
  const work = fixture(t);
  writeFileSync(join(work, "routes-ready"), "");
  writeFileSync(join(work, "sources.json"), JSON.stringify({ bn0: "left", bn1: "right" }));
  writeFileSync(
    join(work, "docker"),
    `#!/bin/sh
case "$*" in
  "container inspect "*) exit 1 ;;
  "inspect closed-validator-1 closed-validator-right-1") echo '[{"State":{"Running":true}},{"State":{"Running":true}}]' ;;
  "compose -p closed -f tools/l1/compose.yaml --profile da stop") touch "$METIS_BRIDGE_WORK/stopped" ;;
  *) exit 33 ;;
esac
`,
    { mode: 0o700 },
  );
  writeFileSync(join(work, "curl"), "#!/bin/sh\nexit 7\n", { mode: 0o700 });
  await assert.rejects(
    invoke("bash", ["tools/devnet/bridge.sh", "down"], {
      cwd,
      env: {
        ...process.env,
        PATH: work + ":" + process.env.PATH,
        METIS_BRIDGE_WORK: work,
        COMPOSE_PROJECT_NAME: "closed",
      },
    }),
  );
  assert(existsSync(join(work, "stopped")), "both validator services must stop");
  assert(!existsSync(join(work, "beacon-resume.json")));
});

test("a planned pause can cross a boundary but cannot lose a complete committee period", async (t) => {
  const work = fixture(t);
  mkdirSync(join(work, "source"));
  const genesis = 1_700_000_000;
  writeFileSync(
    join(work, "source/authority.json"),
    JSON.stringify({ beaconGenesis: { genesis_time: String(genesis) }, slotSeconds: 3 }),
  );
  writeFileSync(
    join(work, "beacon-resume.json"),
    JSON.stringify({
      envelope: {
        signed_execution_payload_envelope: { message: { payload: { slot_number: "238" } } },
      },
    }),
  );
  const check = (slot) =>
    invoke(
      "bash",
      [
        "-euc",
        `work=$1
bn0=local
curl() { echo '{"data":{"SLOTS_PER_EPOCH":"8","EPOCHS_PER_SYNC_COMMITTEE_PERIOD":"8"}}'; }
source tools/l1/committee.sh
check_resume_period "$2"`,
        "check",
        work,
        String(genesis + slot * 3),
      ],
      { cwd },
    );
  await check(255);
  await check(256);
  await check(319);
  await assert.rejects(check(320), /Missing sync committee period 4 after saved slot 238/);
  await assert.rejects(check(512), /Missing sync committee period 4 after saved slot 238/);
});

test("Hoodi input rejects the activation slot and duplicate registrations before collection", async (t) => {
  const work = fixture(t);
  const input = join(work, "input.json");
  const output = join(work, "evidence");
  const hash = (n) => toHex(n, { size: 32 });
  for (const [targetSlot, historical] of [
    [4595712, hash(5)],
    [4595713, hash(4)],
  ]) {
    writeFileSync(
      input,
      JSON.stringify({
        sources: {},
        checkpoint: hash(1),
        registry: toHex(1, { size: 20 }),
        registryCodeHash: hash(2),
        historyInstance: hash(3),
        recent: hash(4),
        targetSlot,
        historical,
      }),
    );
    await assert.rejects(
      invoke(process.execPath, ["tools/l1/hoodi.mjs", input, output], { cwd }),
      /AssertionError/,
    );
    assert(!existsSync(output));
  }
});
