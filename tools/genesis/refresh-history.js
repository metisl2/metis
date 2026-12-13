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

const work = mkdtempSync(join(tmpdir(), "metis-refresh-"));
try {
  execFileSync("make", ["contracts-build"], { stdio: "inherit" });
  for (const name of ["manifest.json", "authority.json", "evidence.json"]) {
    copyFileSync(join(genesis, name), join(work, name));
  }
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
      work,
    ]);
    writeJSON(join(work, file), raw);
  }

  const env = {
    ...process.env,
    METIS_GENESIS_SOURCE_DIR: work,
    METIS_HISTORY_EXPORT: "",
    METIS_MIXED_HISTORY: "",
    METIS_L1_SOURCES: "",
    METIS_REQUEST_HISTORY_EXPORT: "",
  };
  const outputs = ["genesis_state.json"];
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
    for (const file of freshNetworkFiles(work)) {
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
  const requests = readdirSync(join(vectors, "requests"))
    .filter((name) => name.endsWith(".json.gz"))
    .map((name) => name.slice(0, -".json.gz".length));
  const openings = join(work, "maximum-record-openings.json");
  const fullBlock = join(work, "full-block-interval");
  mkdirSync(fullBlock);
  execFileSync(
    "go",
    [
      "test",
      "-count=1",
      "./node",
      "-run",
      "^(" + [...requests, "TestExecutionBlockSize", "TestExecutionHashArchive"].join("|") + ")$",
    ],
    {
      env: {
        ...env,
        METIS_REQUEST_HISTORY_EXPORT: join(work, "requests"),
        METIS_MAX_RECORD_OPENINGS: openings,
        METIS_EXECUTION_VECTOR_EXPORT: work,
        METIS_FULL_BLOCK_EXPORT: fullBlock,
      },
      stdio: "inherit",
    },
  );
  // Re-sign only after all underlying request and execution histories exist.
  execFileSync("go", ["test", "-count=1", "./node", "-run", "^TestSignedOpenParentBudget$"], {
    env: {
      ...env,
      METIS_REQUEST_HISTORY_EXPORT: join(work, "requests"),
      METIS_EXECUTION_VECTOR_EXPORT: work,
    },
    stdio: "inherit",
  });
  if (rebuild) {
    for (const kind of ["source", "gloas"]) {
      const archive = kind + "-history.tar.gz";
      const history = mkdtempSync(join(work, kind));
      await extract({ file: join(vectors, archive), cwd: history });
      copyFileSync(join(work, "manifest.json"), join(history, "manifest.json"));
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
          history,
        ]);
        writeJSON(join(history, file), raw);
      }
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
    const sourceFees = "source-update-fees.json.gz";
    execFileSync("go", ["test", "-count=1", "./node", "-run", "^TestSourceUpdateFees$"], {
      env: {
        ...env,
        METIS_SOURCE_FEES_EXPORT: join(work, sourceFees),
        METIS_SOURCE_HISTORY_ARCHIVE: join(work, "source-history.tar.gz"),
      },
      stdio: "inherit",
    });
    outputs.push(sourceFees);
  }
  for (const file of freshNetworkFiles(work)) {
    copyFileSync(join(work, file), join(fullBlock, file));
  }
  const fullBlockArchive = join(work, "full-block-history.tar.gz");
  await create(
    {
      cwd: fullBlock,
      file: fullBlockArchive,
      portable: true,
      noMtime: true,
      gzip: true,
    },
    readdirSync(fullBlock).sort(),
  );
  const witnessExport = join(work, "witness");
  execFileSync(
    "go",
    ["test", "-count=1", "./rpc", "-run", "^TestArchivedWitnessRPC$/^full-block-interval$"],
    {
      env: {
        ...env,
        METIS_WITNESS_FIXTURE_ARCHIVE: fullBlockArchive,
        METIS_WITNESS_FIXTURE_EXPORT: witnessExport,
      },
      stdio: "inherit",
    },
  );
  for (const file of generatedGenesisFiles(work)) {
    copyFileSync(join(work, file), join(genesis, file));
  }
  for (const file of [
    "oversized.json.gz",
    "oversized-wrong-hash.json.gz",
    "wrong-hash.json.gz",
    "stale-open.json.gz",
  ]) {
    copyFileSync(join(work, file), join(vectors, "execution-parameters", file));
  }
  copyFileSync(openings, join(vectors, "da/maximum-record-openings.json"));
  const fullBlockVectors = join(vectors, "full-block-interval");
  copyFileSync(fullBlockArchive, join(fullBlockVectors, "history.tar.gz"));
  copyFileSync(join(fullBlock, "over-budget.hex"), join(fullBlockVectors, "over-budget.hex"));
  for (const file of ["interval.json", "public.json", "normal.json"]) {
    copyFileSync(join(witnessExport, "full-block-interval", file), join(fullBlockVectors, file));
  }
  cpSync(join(work, "requests"), join(vectors, "requests"), { recursive: true });
  for (const file of outputs) copyFileSync(join(work, file), join(vectors, file));
} finally {
  rmSync(work, { recursive: true, force: true });
}
