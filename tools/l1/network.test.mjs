import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join, relative } from "node:path";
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

function nextestFixture(t) {
  const root = fixture(t);
  mkdirSync(join(root, "tools"));
  for (const file of ["tools/nextest.sh", "tools/nextest.version"]) {
    writeFileSync(join(root, file), readFileSync(join(cwd, file)));
  }
  return root;
}

test("bootstrap-nextest verifies the downloaded binary before replacing the local copy", async (t) => {
  const root = nextestFixture(t);
  const pin = join(root, "tools/nextest.version");
  const binary = join(root, ".local/bin/cargo-nextest");
  const bin = join(root, "bin");
  mkdirSync(bin);
  // Stand in for the upstream installer without fetching a release in unit tests.
  writeFileSync(
    join(bin, "curl"),
    `#!/bin/sh
cat <<'INSTALL'
set -eu
test "$1" = --version
test "$3" = --install-dir
printf '#!/bin/sh\\necho cargo-nextest %s\\n' "\${REPORTED_VERSION:-$2}" > "$4/cargo-nextest"
chmod +x "$4/cargo-nextest"
INSTALL
exit "\${DOWNLOAD_STATUS:-0}"
`,
    { mode: 0o700 },
  );
  const bootstrap = (env = {}) =>
    invoke("make", ["-f", join(cwd, "Makefile"), "bootstrap-nextest"], {
      cwd: root,
      env: { PATH: bin + ":/usr/bin:/bin", ...env },
    });
  writeFileSync(pin, "1.2.3\n");
  await bootstrap();
  const installed = () => invoke(binary, ["nextest", "--version"]).then(({ stdout }) => stdout);
  assert.equal(await installed(), "cargo-nextest 1.2.3\n");

  writeFileSync(pin, "1.2.4\n");
  await assert.rejects(bootstrap({ DOWNLOAD_STATUS: "18" }));
  await assert.rejects(
    bootstrap({ REPORTED_VERSION: "1.2.4-rc.1" }),
    /Expected cargo-nextest 1\.2\.4/,
  );
  assert.equal(await installed(), "cargo-nextest 1.2.3\n");
  await bootstrap();
  assert.equal(await installed(), "cargo-nextest 1.2.4\n");
});

test("Bridge checks nextest before preparing a devnet and rejects an incorrect local pin", async (t) => {
  const root = nextestFixture(t);
  mkdirSync(join(root, "tools/da"));
  const script = join(root, "tools/da/settlement-live.sh");
  writeFileSync(script, readFileSync(join(cwd, "tools/da/settlement-live.sh")));
  const options = { cwd, env: { PATH: "/usr/bin:/bin" } };
  const bridge = () => invoke("bash", [script, "bridge"], options);
  await assert.rejects(bridge(), /make bootstrap-nextest/);
  const install = (dir, version) => {
    mkdirSync(join(root, dir), { recursive: true });
    writeFileSync(
      join(root, dir, "cargo-nextest"),
      `#!/bin/sh
test "$*" = "nextest --version" || exit 2
echo "cargo-nextest ${version} (test build)"
`,
      { mode: 0o700 },
    );
  };
  const pin = readFileSync(join(root, "tools/nextest.version"), "utf8").trim();
  install("bin", pin);
  options.env.PATH = join(root, "bin") + ":" + options.env.PATH;
  await invoke("bash", [join(root, "tools/nextest.sh"), "--check"], options);
  install(".local/bin", pin + "-rc.1");
  await assert.rejects(bridge(), /Expected cargo-nextest.*-rc\.1/);
  assert.ok(!existsSync(join(root, "build")));
});

test("source capture runs publication_history with the repository's cargo-nextest", async (t) => {
  const root = nextestFixture(t);
  const script = join(root, "tools/l1/source-history.sh");
  mkdirSync(join(root, "tools/l1"), { recursive: true });
  writeFileSync(script, readFileSync(join(cwd, "tools/l1/source-history.sh")));
  mkdirSync(join(root, ".local/bin"), { recursive: true });
  writeFileSync(
    join(root, ".local/bin/cargo-nextest"),
    `#!/bin/sh
if test "$*" = "nextest --version"; then echo "cargo-nextest $(cat tools/nextest.version)"; exit; fi
test -d "$METIS_REPLAY_HISTORY_DIR" || exit 1
echo "$*"
exit "$REPLAY_CODE"
`,
    { mode: 0o700 },
  );
  // The capture commands must keep the caller’s minimal PATH.
  const capture = (code) =>
    invoke(
      "bash",
      [
        "-c",
        `go() {
  [[ $PATH == /usr/bin:/bin ]] || return 1
  if [[ $1 == build ]]; then ln -s "$(type -P true)" "$3"; fi
}
cp() { :; }
jq() { :; }
sleep() { :; }
curl() { :; }
node() {
  [[ $PATH == /usr/bin:/bin ]] || return 1
  if [[ $1 == -e ]]; then echo publish; fi
}
source "$0" .`,
        script,
      ],
      { cwd, env: { PATH: "/usr/bin:/bin", REPLAY_CODE: String(code) }, timeout: 10_000 },
    );
  const { stdout } = await capture(0);
  assert.match(
    stdout,
    /^nextest run --locked -p metis-protocol --test consensus --no-tests=fail -- --exact publication_history\npublish$/m,
  );
  await assert.rejects(capture(4), (err) => {
    assert.equal(err.code, 4);
    assert.doesNotMatch(err.stdout, /^publish$/m);
    return true;
  });
});

test("new networks ignore the unversioned ethgen cache and reuse the pinned generator", async (t) => {
  const work = fixture(t);
  const bin = join(work, ".local/bin");
  mkdirSync(bin, { recursive: true });
  writeFileSync(join(bin, "ethgen"), "#!/bin/sh\nexit 1\n", { mode: 0o700 });
  writeFileSync(
    join(work, "go"),
    `#!/bin/sh
set -eu
test "$1" = install
echo "$2" >> installs
cp .local/bin/ethgen "$GOBIN/ethgen"`,
    { mode: 0o700 },
  );
  const resolve = (ETHGEN) =>
    invoke(
      "bash",
      [
        "-ec",
        'source "$1"; test -x "$generator"; echo "$generator"',
        "test",
        join(cwd, "tools/l1/ethgen.sh"),
      ],
      {
        cwd: work,
        env: { ...process.env, PATH: work + ":" + process.env.PATH, ETHGEN },
      },
    );
  const installed = (await resolve("")).stdout.trim();
  assert.notEqual(installed, join(bin, "ethgen"));
  assert.equal((await resolve("")).stdout.trim(), installed);
  assert.equal((await resolve(join(bin, "ethgen"))).stdout.trim(), join(bin, "ethgen"));
  assert.equal(
    readFileSync(join(work, "installs"), "utf8"),
    "github.com/islishude/eth-genesis-generator/cmd/ethgen@v0.0.5\n",
  );
});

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
  writeFileSync(join(work, "node"), "#!/bin/sh\necho 'missing local accounts' >&2\nexit 1\n", {
    mode: 0o700,
  });
  await assert.rejects(up(), /missing local accounts/);
  assert(!existsSync(join(work, "compose-project")));
  rmSync(join(work, "node"));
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

// Bash evaluates this subscript on every arithmetic read of SECONDS. The file
// lets a mock RPC advance the clock in the parent shell from a subshell.
const retryClock = `
unset SECONDS
ticks=(0 119 120)
echo 0 >"$work/tick"
SECONDS='ticks[$(<"$work/tick")]'
sleep() {
  local tick=$(<"$work/tick")
  (( tick < 2 )) || exit 1
  echo $((tick+1)) >"$work/tick"
}`;

test("Beacon readiness does not let the second EL start before Geth IPC", async (t) => {
  const work = fixture(t);
  for (const dir of ["consensus", "execution"])
    mkdirSync(join(work, "network", dir), { recursive: true });
  writeFileSync(
    join(work, "network/consensus/config.yaml"),
    'PRESET_BASE: "minimal"\nGLOAS_FORK_EPOCH: 0\n',
  );
  writeFileSync(
    join(work, "network/execution/genesis.json"),
    '{"config":{"osakaTime":0,"amsterdamTime":0}}',
  );
  writeFileSync(join(work, "validator-keys.json"), "{}");
  const start = (mode) =>
    invoke(
      "bash",
      [
        "-c",
        `set -euo pipefail
work=$1
mode=$2
compose=(mock_compose)
docker() {
  case "$*" in
    "volume inspect dual_validator-data") return 1 ;;
    "volume inspect dual_prysm-validator dual_lighthouse-validator") return 0 ;;
    "logs bn0") echo 'Running node with peer id of beacon' ;;
    "inspect "*) echo '[{"NetworkSettings":{"Networks":{"test":{"IPAddress":"10.0.0.1"}}}}]' ;;
    *) return 33 ;;
  esac
}
curl() { return 0; }
${retryClock}
mock_compose() {
  case "$*" in
    "config --format json") echo '{"name":"dual"}' ;;
    "up -d el0 bn0") return 0 ;;
    "port bn0 3500") echo '127.0.0.1:3500' ;;
    "ps -q "*) echo "$3" ;;
    "exec -T el0 "*geth*geth.ipc)
      if [[ $mode == timeout ]] || (( SECONDS == 0 )); then return 1; fi
      if [[ $mode == late ]]; then
        echo "$5" >"$work/limit"
        sleep 1
      fi
      echo '"enode://ready@127.0.0.1:30303"' ;;
    "up -d el1 bn1") echo "$EL_PEER"; exit 0 ;;
    *) return 33 ;;
  esac
}
source tools/l1/start.sh || exit 1`,
        "start",
        work,
        mode,
      ],
      { cwd, timeout: 10_000 },
    );
  assert.equal((await start("delayed")).stdout.trim(), "enode://ready@10.0.0.1:30303");
  await assert.rejects(start("late"), /Geth enode unavailable/);
  assert.equal(readFileSync(join(work, "limit"), "utf8").trim(), "1");
  await assert.rejects(start("timeout"), /Geth enode unavailable/);
});

test("reorg evidence waits only for the matching Gloas block to finish execution", async (t) => {
  const work = fixture(t);
  const block = (optimistic, hash = "0xaa", slot = "116") => ({
    version: "gloas",
    finalized: true,
    execution_optimistic: optimistic,
    data: {
      message: {
        slot,
        body: { signed_execution_payload_bid: { message: { block_hash: hash } } },
      },
    },
  });
  const capture = (first, next = block(false), mode = "normal") =>
    invoke(
      "bash",
      [
        "-euc",
        `first=$1
next=$2
mode=$3
work=$4
${retryClock}
curl() {
  [[ \${!#} == local/eth/v2/beacon/blocks/116 ]] || exit 1
  if (( SECONDS == 0 )); then echo "$first"; return; fi
  if [[ $mode == late ]]; then
    echo "max-time=$3" >&2
    sleep 1
  fi
  echo "$next"
}
source tools/da/reorg-block.sh local 116 0xaa`,
        "check",
        JSON.stringify(first),
        JSON.stringify(next),
        mode,
        work,
      ],
      { cwd, timeout: 5000 },
    );
  assert.deepEqual(JSON.parse((await capture(block(true))).stdout), block(false));
  await assert.rejects(capture(block(true), block(false), "late"), (error) => {
    assert.match(error.stderr, /max-time=1\n/);
    assert.match(error.stderr, /after 120s/);
    assert.equal(error.stdout, "");
    return true;
  });
  await assert.rejects(capture(block(true), block(true)), /still optimistic at slot 116/);
  await assert.rejects(capture(block(true, "0xbb")), /Unexpected Gloas block/);
  await assert.rejects(capture(block(true), block(false, "0xbb")), /Unexpected Gloas block/);
  await assert.rejects(capture(block(false, "0xaa", "117")), /Unexpected Gloas block/);
  await assert.rejects(capture(block(undefined)), /Missing execution status/);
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
  "inspect closed-prysm-validator-1 closed-lighthouse-validator-1") echo '[{"State":{"Running":true}},{"State":{"Running":true}}]' ;;
  "compose -p closed -f tools/l1/compose.yaml --profile da stop") touch "$METIS_BRIDGE_WORK/stopped" ;;
  *) exit 33 ;;
esac
`,
    { mode: 0o700 },
  );
  const down = () =>
    invoke("bash", ["tools/devnet/bridge.sh", "down"], {
      cwd,
      env: {
        ...process.env,
        PATH: work + ":" + process.env.PATH,
        METIS_BRIDGE_WORK: work,
        COMPOSE_PROJECT_NAME: "closed",
      },
    });
  writeFileSync(join(work, "curl"), "#!/bin/sh\nexit 7\n", { mode: 0o700 });
  await assert.rejects(down());
  assert(existsSync(join(work, "stopped")), "both validator services must stop");
  assert(!existsSync(join(work, "beacon-resume.json")));

  // A stalled HTTP response must also reach the Compose shutdown path.
  rmSync(join(work, "curl"));
  rmSync(join(work, "stopped"));
  const server = createServer((req) => assert.equal(req.url, "/eth/v1/config/spec"));
  server.setTimeout(8_000, (socket) => socket.destroy());
  await new Promise((ready) => server.listen(0, "127.0.0.1", ready));
  t.after(() => server[Symbol.asyncDispose]());
  const bn0 = "http://127.0.0.1:" + server.address().port;
  writeFileSync(join(work, "sources.json"), JSON.stringify({ bn0, bn1: "right" }));
  await assert.rejects(down(), /curl: \(28\)/);
  assert(existsSync(join(work, "stopped")), "stalled Beacon left validators running");
  assert(!existsSync(join(work, "beacon-resume.json")));

  // One corrupt member record must not leave the other nodes or the L1 signers running.
  rmSync(join(work, "stopped"));
  rmSync(join(work, "routes-ready"));
  for (const name of ["validator", "sequencer-b"]) mkdirSync(join(work, name));
  writeFileSync(join(work, "validator/pid"), "invalid");
  writeFileSync(join(work, "sequencer-b/pid"), "99999999");
  await assert.rejects(down(), /invalid pid/);
  assert(existsSync(join(work, "validator/pid")));
  assert(!existsSync(join(work, "sequencer-b/pid")));
  assert(existsSync(join(work, "stopped")));
});

test("a planned pause avoids a late Gloas head and a block with sidecars", async (t) => {
  const work = fixture(t);
  mkdirSync(join(work, "source"));
  writeFileSync(join(work, "source/authority.json"), '{"slotSeconds":3}');
  writeFileSync(join(work, "sources.json"), '{"bn0":"left","bn1":"right"}');
  const command = (name, body) =>
    writeFileSync(join(work, name), "#!/bin/sh\nset -eu\n" + body + "\n", { mode: 0o700 });
  command(
    "go",
    `echo '#!/bin/sh' > "$4"
echo 'echo "--- PASS: TestLiveCommittee (0.01s)"' >> "$4"
chmod +x "$4"`,
  );
  command(
    "docker",
    `case "$1" in
  inspect) echo '[{"State":{"Running":true}},{"State":{"Running":true}}]' ;;
  stop) cat "$WORK/slot" >> "$WORK/stops" ;;
  *) exit 33 ;;
esac`,
  );
  // At 566 the saved head could not be replayed after Lighthouse advanced
  // finality from 544 to 552. Slot 568 still requires a blob sidecar.
  writeFileSync(join(work, "slot"), "566\n");
  command("sleep", 'echo $(($(cat "$WORK/slot")+1)) > "$WORK/slot"');
  command(
    "curl",
    `n=$(cat "$WORK/slot")
case "$*" in
  */config/spec) echo '{"data":{"SLOTS_PER_EPOCH":"8","EPOCHS_PER_SYNC_COMMITTEE_PERIOD":"8"}}' ;;
  */headers/head) echo '{"execution_optimistic":false,"data":{"canonical":true,"root":"r'$n'"}}' ;;
  */blocks/*)
    blobs='[]'
    if [ "$n" = 568 ]; then blobs='["blob"]'; fi
    echo '{"version":"gloas","data":{"message":{"slot":"'$n'","body":{"signed_execution_payload_bid":{"message":{"blob_kzg_commitments":'$blobs'}}}}}}' ;;
  */execution_payload_envelopes/r"$n") echo '{"data":{"message":{"beacon_block_root":"r'$n'"}}}' ;;
  *) exit 33 ;;
esac`,
  );
  await invoke("bash", ["tools/devnet/bridge-beacon.sh", "capture", work], {
    cwd,
    env: {
      ...process.env,
      PATH: work + ":" + process.env.PATH,
      WORK: work,
      COMPOSE_PROJECT_NAME: "dual",
    },
  });
  assert.equal(JSON.parse(readFileSync(join(work, "beacon-resume.json"))).root, "r569");
  assert.equal(readFileSync(join(work, "stops"), "utf8"), "569\n");
});

test("a planned pause needs slots for both a header and its later committee signature", async (t) => {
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
  // Period 4 ends at 319. A header at 319 can only be signed in period 5.
  await assert.rejects(check(319), /Missing sync committee period 4 after saved slot 238/);
  await assert.rejects(check(320), /Missing sync committee period 4 after saved slot 238/);
  await assert.rejects(check(512), /Missing sync committee period 4 after saved slot 238/);
});

const minimalSpec = {
  PRESET_BASE: "minimal",
  GLOAS_FORK_EPOCH: "0",
  SLOTS_PER_EPOCH: "8",
  EPOCHS_PER_SYNC_COMMITTEE_PERIOD: "8",
  CHURN_LIMIT_QUOTIENT_GLOAS: "16",
  CONSOLIDATION_CHURN_LIMIT_QUOTIENT: "32",
  MAX_PER_EPOCH_ACTIVATION_CHURN_LIMIT_GLOAS: "128000000000",
};

function bridgeRestart(t) {
  const work = fixture(t);
  const write = (name, value) => writeFileSync(join(work, name), value);
  const command = (name, script) =>
    writeFileSync(join(work, name), "#!/bin/sh\nset -eu\n" + script, { mode: 0o700 });
  for (const dir of ["network/consensus", "network/execution", "source"])
    mkdirSync(join(work, dir), { recursive: true });
  write("network/consensus/genesis.ssz", "fixture");
  write("network/consensus/config.yaml", 'PRESET_BASE: "minimal"\nGLOAS_FORK_EPOCH: 0\n');
  write("network/execution/genesis.json", '{"config":{"amsterdamTime":0,"osakaTime":0}}');
  write("source/authority.json", '{"beaconGenesis":{"genesis_time":"1700000000"},"slotSeconds":3}');
  write("validator-keys.json", '{"prysm":["a"],"lighthouse":["b"]}');
  write("routes-ready", "");
  write("route.json", "{}");
  write("bridge.json", "{}");
  command("date", "echo $((1700000000 + (TIP+1)*3))");
  command("sleep", "exit 77"); // Unexpected wait for an old or mismatched head.
  command(
    "docker",
    `
case "$*" in
  "inspect dual-el0-1 dual-el1-1 dual-bn0-1 dual-bn1-1 dual-prysm-validator-1 dual-lighthouse-validator-1")
    grep -qx running "$METIS_BRIDGE_WORK/validators" 2>/dev/null || exit 1
    jq -n '[range(6) | {State:{Running:true}}]' ;;
  "volume inspect dual_validator-data") exit 1 ;;
  "volume inspect dual_prysm-validator dual_lighthouse-validator") ;;
  *" config --format json") echo '{"name":"dual"}' ;;
  *" port bn1 "*) echo '127.0.0.1:5052' ;;
  *" port "*) echo '127.0.0.1:1234' ;;
  *" ps -q "*) echo peer ;;
  "logs peer") echo 'Running node with peer id of test' ;;
  "inspect peer") echo '[{"NetworkSettings":{"Networks":{"test":{"IPAddress":"127.0.0.1"}}}}]' ;;
  *" exec -T el0 "*) echo '"enode://test@localhost"' ;;
  *" up -d el"*) ;;
  *" up -d prysm-validator lighthouse-validator") echo running > "$METIS_BRIDGE_WORK/validators" ;;
  *" stop prysm-validator lighthouse-validator") echo stopped > "$METIS_BRIDGE_WORK/validators" ;;
  *) echo "Unexpected Docker command $*" >&2; exit 33 ;;
esac`,
  );
  command(
    "curl",
    `
case "$*" in
  *:5052/eth/v1/config/spec) cat "$METIS_BRIDGE_WORK/bn1.json" ;;
  */config/spec) cat "$METIS_BRIDGE_WORK/bn0.json" ;;
  */genesis/validators) echo '{"data":[{"validator":{"pubkey":"a"}},{"validator":{"pubkey":"b"}}]}' ;;
  */genesis) echo '{}' ;;
  *eth_chainId*) echo '{"result":"0xb81ed"}' ;;
  */headers/head) echo '{"execution_optimistic":false,"data":{"canonical":true,"root":"root'$TIP'"}}' ;;
  */execution_payload_envelopes/root"$TIP") echo '{"data":{"message":{"beacon_block_root":"root'$TIP'","payload":{"slot_number":"'$TIP'","block_number":"'$HEIGHT'","block_hash":"hash'$HEIGHT'"}}}}' ;;
  *) exit 33 ;;
esac`,
  );
  command(
    "cast",
    `
if [ "$1" = block-number ]; then echo $((HEIGHT+1)); else echo "hash$2"; fi`,
  );
  command(
    "go",
    `
if [ "$1" = build ]; then exit 42; fi # Stop at the first Metis build.
test "$1" = test
test "$TIP" != 58 || exit 1
cat > "$4" <<'EOF'
#!/bin/sh
echo "$METIS_COMMITTEE_AFTER" > "$METIS_BRIDGE_WORK/after"
echo '--- PASS: TestLiveCommittee (0.01s)'
EOF
chmod +x "$4"`,
  );
  const up = (slot, height) =>
    invoke("bash", ["tools/devnet/bridge.sh", "up"], {
      cwd,
      env: {
        ...process.env,
        PATH: work + ":" + process.env.PATH,
        COMPOSE_PROJECT_NAME: "dual",
        METIS_BRIDGE_WORK: relative(cwd, work),
        TIP: String(slot),
        HEIGHT: String(height),
      },
    });
  const read = (file) => readFileSync(join(work, file), "utf8").trim();
  const spec = (node, changes = {}) =>
    write(node + ".json", JSON.stringify({ data: { ...minimalSpec, ...changes } }));
  spec("bn0");
  spec("bn1");
  return { work, up, read, spec };
}

test("require minimal Gloas churn on both Beacons before resuming either validator", async (t) => {
  const { work, up, read, spec } = bridgeRestart(t);
  for (const [node, change] of [
    ["bn1", { CHURN_LIMIT_QUOTIENT_GLOAS: "32768" }],
    ["bn0", { CONSOLIDATION_CHURN_LIMIT_QUOTIENT: "65536" }],
    ["bn1", { MAX_PER_EPOCH_ACTIVATION_CHURN_LIMIT_GLOAS: "256000000000" }],
    ["bn0", { CHURN_LIMIT_QUOTIENT_GLOAS: undefined }],
  ]) {
    spec(node, change);
    await assert.rejects(up(121, 102), /minimal Gloas configuration/);
    assert(!existsSync(join(work, "beacon-revalidated.json")));
    assert.equal(read("validators"), "stopped");
    spec(node);
  }
});

test("an interrupted restart rediscovers the common tip before restarting both validators", async (t) => {
  const { work, up, read } = bridgeRestart(t);
  await assert.rejects(up(58, 49), /Cannot authenticate finality/);
  assert.equal(read("validators"), "stopped");
  assert(!existsSync(join(work, "beacon-resume.json")));
  assert.equal(JSON.parse(read("beacon-revalidated.json")).root, "root58");
  // The validators produced blocks before the interruption. Both databases
  // now agree on slot 121. New finality must exceed this newer execution.
  await assert.rejects(up(121, 102), { code: 42 });
  assert.equal(read("after"), "102");
  assert.equal(JSON.parse(read("beacon-restored.json")).root, "root121");
  assert.equal(read("validators"), "running");

  // An already running pair must not be stopped and revalidated on another up.
  await assert.rejects(up(122, 103), { code: 42 });
  assert.equal(read("after"), "102");
  assert.equal(read("validators"), "running");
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
