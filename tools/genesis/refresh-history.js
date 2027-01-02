// Refresh the default Genesis and signed histories using its live L1 reference pairs.
import { freshNetworkFiles, generatedGenesisFiles } from "./package.mjs";
import { execFileSync } from "node:child_process";
import {
  copyFileSync,
  cpSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { create, extract } from "tar";

const root = fileURLToPath(new URL("../../", import.meta.url));
process.chdir(root);
const genesis = "spec/genesis";
const vectors = "spec/testvectors";
function writeJSON(path, raw) {
  writeFileSync(path, JSON.stringify(JSON.parse(raw), null, 2) + "\n");
}

function generateGenesis(directory) {
  for (const [command, file] of [
    ["generate", "commitments.json"],
    ["records", "genesis_state.json"],
  ]) {
    const raw = execFileSync("go", [
      "run",
      "./cmd/metis-node",
      "genesis",
      ...(command === "records" ? ["inspect", command] : [command]),
      "--network",
      directory,
    ]);
    writeJSON(join(directory, file), raw);
  }
}

const work = mkdtempSync(join(tmpdir(), "metis-refresh-"));
try {
  execFileSync("make", ["contracts-build"], { stdio: "inherit" });
  for (const name of ["manifest.json", "authority.json", "evidence.json"]) {
    copyFileSync(join(genesis, name), join(work, name));
  }
  generateGenesis(work);

  const env = {
    ...process.env,
    METIS_GENESIS_SOURCE_DIR: work,
    METIS_HISTORY_EXPORT: "",
    METIS_MIXED_HISTORY: "",
    METIS_L1_SOURCES: "",
    METIS_REQUEST_HISTORY_EXPORT: "",
    METIS_PRODUCTION_EXPORT: "",
    METIS_FULL_KEY_EXPIRY: "",
  };
  const outputs = ["genesis_state.json", "schedule-history.json", "predeploy-fork.json"];
  const rebuild = process.argv.includes("--offline");
  for (const [name, scenario, variable] of [
    ["normal", "TestIndependentHistory", "METIS_HISTORY_EXPORT"],
    ["consensus", "(TestMixedHistory|TestSuccessiveRecoveryRounds)", "METIS_MIXED_HISTORY"],
  ]) {
    const history = mkdtempSync(join(work, name));
    const sources = name === "normal" && !rebuild ? join(root, "build/l1/sources.json") : "";
    execFileSync("go", ["test", "-count=1", "./node", "-run", "^" + scenario + "$"], {
      env: {
        ...env,
        [variable]: history,
        METIS_L1_SOURCES: sources,
        METIS_REBUILD_GENESIS_FIXTURES: rebuild ? "1" : "",
      },
      stdio: "inherit",
    });
    const head = name + "-head.json";
    const archive = name + "-history.tar.gz";
    writeJSON(join(work, head), readFileSync(join(history, "head.json")));
    const files = readdirSync(history)
      .filter((file) => file !== "head.json")
      .sort();
    for (const file of freshNetworkFiles) {
      copyFileSync(join(work, file), join(history, file));
      files.push(file);
    }
    await create(
      { cwd: history, file: join(work, archive), portable: true, noMtime: true, gzip: true },
      files,
    );
    outputs.push(head, archive);
    if (name === "normal") {
      copyFileSync(join(history, "1.ssz"), join(work, "normal.ssz"));
      outputs.push("normal.ssz");
    }
  }
  if (rebuild) {
    for (const kind of ["source", "gloas"]) {
      const archive = kind + "-history.tar.gz";
      const history = mkdtempSync(join(work, kind));
      await extract({ file: join(vectors, archive), cwd: history });
      copyFileSync(join(work, "manifest.json"), join(history, "manifest.json"));
      generateGenesis(history);
      execFileSync("go", ["test", "-count=1", "./node", "-run", "^TestMixedHistory$"], {
        env: {
          ...env,
          METIS_REBUILD_GENESIS_FIXTURES: "1",
          METIS_MIXED_HISTORY: history,
          METIS_GENESIS_SOURCE_DIR: history,
          METIS_SOURCE_HISTORY: join(history, "1.history.json"),
          METIS_ALTERNATE_HISTORY: join(history, "1.alternate.history.json"),
        },
        stdio: "inherit",
      });
      await create(
        { cwd: history, file: join(work, archive), portable: true, noMtime: true, gzip: true },
        readdirSync(history).sort(),
      );
      outputs.push(archive);
    }
    env.METIS_SOURCE_HISTORY_ARCHIVE = join(work, "source-history.tar.gz");
  }
  const requests = readdirSync(join(vectors, "requests"))
    .filter((name) => /^Test.*\.json(?:\.gz)?$/.test(name))
    .map((name) => name.split(".")[0]);
  const maximumBlobs = join(work, "maximum-record-blobs.json");
  const blocks = ["full-block-interval", "state-block-interval"];
  const combined = join(work, "origin-queue-minbond");
  const minbond = join(work, "minbond-interval");
  for (const directory of [combined, minbond, ...blocks.map((name) => join(work, name))]) {
    mkdirSync(directory);
  }
  execFileSync(
    "go",
    [
      "test",
      "-count=1",
      "-timeout=45m",
      "./node",
      "-run",
      "^(" +
        [
          ...requests,
          "TestValidatorColdStart",
          "TestValidatorIndexExhaustion",
          "TestMixedProduction",
          "TestValidatorReentry",
          "TestConcentratedKeySettlement",
          "TestKeyExpiryWithWithdrawals",
          "TestFullBlockStateInterval",
          "TestExecutionBlockSize",
          "TestExecutionHashArchive",
          "TestPenaltyTransitionExport",
          "TestParentBeforeNormalExport",
          "TestScheduledHubBacklog",
          "TestInstalledScheduleExtension",
          "TestPredeployForkHistory",
        ].join("|") +
        ")$",
    ],
    {
      env: {
        ...env,
        METIS_REQUEST_HISTORY_EXPORT: join(work, "requests"),
        METIS_PRODUCTION_EXPORT: join(work, "production"),
        METIS_REENTRY_EXPORT: work,
        METIS_MAX_RECORD_BLOBS: maximumBlobs,
        METIS_COMPACT_EXPORT: work,
        METIS_SCHEDULE_HISTORY_EXPORT: work,
        METIS_PREDEPLOY_FORK_EXPORT: work,
        METIS_EXECUTION_VECTOR_EXPORT: work,
        METIS_FULL_BLOCK_EXPORT: join(work, blocks[0]),
        METIS_STATE_BLOCK_EXPORT: join(work, blocks[1]),
        METIS_COMBINED_EXPORT: combined,
      },
      stdio: "inherit",
    },
  );
  // Re-sign only after all underlying request and execution histories exist.
  execFileSync(
    "go",
    ["test", "-count=1", "./node", "-run", "^Test(SignedOpenParentBudget|MinBondIntervals)$"],
    {
      env: {
        ...env,
        METIS_REQUEST_HISTORY_EXPORT: join(work, "requests"),
        METIS_EXECUTION_VECTOR_EXPORT: work,
        METIS_MINBOND_EXPORT: minbond,
      },
      stdio: "inherit",
    },
  );
  if (rebuild) {
    const sourceFees = "source-update-fees.json";
    execFileSync(
      "go",
      [
        "test",
        "-count=1",
        "./node",
        "-run",
        "^Test(SourceUpdateFees|HistoricalDAPrice|FullOriginQueueAndMinBond)$",
      ],
      {
        env: {
          ...env,
          METIS_SOURCE_FEES_EXPORT: join(work, sourceFees),
          METIS_PRICE_EXPORT: work,
          METIS_COMBINED_EXPORT: combined,
        },
        stdio: "inherit",
      },
    );
    outputs.push(sourceFees);
  }
  const witnessExport = join(work, "witness");
  if (rebuild) {
    execFileSync(
      "go",
      ["test", "-count=1", "./rpc", "-run", "^TestArchivedSystemIntervals$/origin"],
      {
        env: {
          ...env,
          METIS_WITNESS_FIXTURE_ARCHIVE: env.METIS_SOURCE_HISTORY_ARCHIVE,
          METIS_WITNESS_FIXTURE_EXPORT: witnessExport,
        },
        stdio: "inherit",
      },
    );
  }
  for (const name of blocks) {
    const block = join(work, name);
    for (const file of freshNetworkFiles) {
      copyFileSync(join(work, file), join(block, file));
    }
    const archive = join(work, name + ".tar.gz");
    await create(
      { cwd: block, file: archive, portable: true, noMtime: true, gzip: true },
      readdirSync(block).sort(),
    );
    execFileSync(
      "go",
      ["test", "-count=1", "./rpc", "-run", "^TestArchivedWitnessRPC$/^" + name + "$"],
      {
        env: {
          ...env,
          METIS_WITNESS_FIXTURE_ARCHIVE: archive,
          METIS_WITNESS_FIXTURE_EXPORT: witnessExport,
        },
        stdio: "inherit",
      },
    );
  }
  if (rebuild) {
    copyFileSync(join(work, "price-history.json.gz"), join(vectors, "da/price-history.json.gz"));
    cpSync(join(witnessExport, "origin-interval"), join(vectors, "origin-interval"), {
      recursive: true,
    });
  }
  for (const file of generatedGenesisFiles) {
    copyFileSync(join(work, file), join(genesis, file));
  }
  copyFileSync(
    join(work, "outbox-execution.json"),
    join(vectors, "bridge", "outbox-execution.json"),
  );
  for (const file of [
    "oversized.json.gz",
    "oversized-wrong-hash.json.gz",
    "wrong-hash.json",
    "penalty-transitions.json.gz",
    "parent-before-normal.json.gz",
    "scheduled-backlog.json.gz",
    "stale-open.json.gz",
  ]) {
    copyFileSync(join(work, file), join(vectors, "execution-parameters", file));
  }
  copyFileSync(join(work, "reentry.blob.gz"), join(vectors, "da/reentry.blob.gz"));
  copyFileSync(join(work, "scheduled.json"), join(vectors, "da/scheduled.json"));
  copyFileSync(maximumBlobs, join(vectors, "da/maximum-record-blobs.json"));
  for (const name of blocks) {
    const destination = join(vectors, name);
    copyFileSync(join(work, name + ".tar.gz"), join(destination, "history.tar.gz"));
    copyFileSync(join(work, name, "over-budget.hex"), join(destination, "over-budget.hex"));
    for (const file of ["interval.json", "public.json", "normal.json"]) {
      copyFileSync(join(witnessExport, name, file), join(destination, file));
    }
  }
  for (const name of ["requests", "production", "origin-queue-minbond", "minbond-interval"]) {
    cpSync(join(work, name), join(vectors, name), { recursive: true });
  }
  for (const file of outputs) copyFileSync(join(work, file), join(vectors, file));
} finally {
  rmSync(work, { recursive: true, force: true });
}
