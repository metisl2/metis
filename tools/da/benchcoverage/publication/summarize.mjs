// Cross-check the two Amsterdam deployments independently of their Go adapters.
import assert from "node:assert/strict";
import { hash } from "node:crypto";
import { readdirSync, readFileSync, statSync, writeFileSync } from "node:fs";
import { decimal } from "../../benchmark-stats.mjs";
import { blobBytes, blobCount } from "../../blob-packing.mjs";

const fork = "amsterdam";
const sizes = [
  1, 2, 5, 6, 7, 8, 11, 12, 13, 18, 19, 24, 25, 65, 78, 79, 128, 129, 133, 193, 248, 249, 255, 256,
];
const gasPerBlob = 131072;
const gasPerLogDataByte = 8;
const groupSize = 6;
const hashPattern = /^0x[0-9a-f]{64}$/;
const addressPattern = /^0x[0-9a-f]{40}$/;
const positiveQuantity = /^0x[1-9a-f][0-9a-f]*$/;
const fullSelector = "d1951ee2";
const compactSelector = "cd12ea18";
const signatures = {
  A: {
    register: "0xfd1c057f9153ed68fab30ea866c76b2fe3cbb3530a232982f8de0410a9c5f845",
    publish: "0x903aabc8d743e961babce11cc62a667d04baa0c6b443455b53efa09b88a70227",
  },
  C: {
    register: "0x38730cf6c4e8602cd3f6b76b5f4264af8471233dc5fe864821bc615b962d72d8",
    publish: "0x44c207bde63c45d62caa42243d893ad84f973408cf3ebad54bca32556f184cda",
  },
};
const read = (path) => JSON.parse(readFileSync(path, "utf8"));

function inputs() {
  assert.equal(sizes.length, 24);
  assert.equal(new Set(sizes).size, 24);
  const files = readdirSync("batches");
  for (const suffix of [".json", ".blobs"]) {
    assert.deepEqual(
      new Set(files.filter((file) => file.endsWith(suffix))),
      new Set(sizes.map((n) => n + suffix)),
    );
  }
  const batches = new Map();
  for (const n of sizes) {
    assert.equal(statSync(`batches/${n}.blobs`).size, n * blobBytes);
    const { BlobVersionedHashes: ordered, ID, Manifest } = read(`batches/${n}.json`);
    assert.ok(Array.isArray(ordered) && ordered.length === n, `expected ${n} hashes`);
    for (const hash of ordered) assert.match(hash, hashPattern);
    assert.match(ID, hashPattern);
    assert.match(Manifest.blobHashesRoot, hashPattern);
    assert.ok(Number.isSafeInteger(Manifest.encodedLength), "encodedLength");
    assert.equal(blobCount(BigInt(Manifest.encodedLength)), n, "Manifest Blob count");
    batches.set(n, { ordered, id: ID, root: Manifest.blobHashesRoot });
  }
  return batches;
}

// Source order affects the compiler's AST IDs in both keys and nested type references.
function normalize(value) {
  if (Array.isArray(value)) return value.map(normalize);
  if (value && typeof value === "object") {
    return Object.fromEntries(
      Object.entries(value)
        .filter(([key]) => key !== "astId")
        .map(([key, child]) => [normalize(key), normalize(child)]),
    );
  }
  return typeof value === "string" ? value.replace(/\)\d+(?=_storage|$)/g, ")") : value;
}

function bytes(hex) {
  assert.match(hex, /^0x(?:[0-9a-fA-F]{2})*$/);
  return Buffer.from(hex.slice(2), "hex");
}

function settlement(scheme) {
  const artifact = read(`${scheme}/contracts/${fork}/L1Settlement.sol/L1Settlement.json`);
  const { compiler, settings } = artifact.metadata;
  assert.ok(compiler.version.startsWith("0.8.39+"));
  assert.equal(settings.viaIR, true);
  assert.equal(settings.evmVersion, fork);
  assert.deepEqual(settings.optimizer, { enabled: true, runs: 200 });
  const layout = normalize(artifact.storageLayout);
  assert.equal(layout.storage.find((x) => x.label === "publishedBitmap")?.slot, "10");
  const runtime = bytes(artifact.deployedBytecode.object);
  console.log(
    scheme,
    fork,
    compiler.version,
    "viaIR runs=200",
    runtime.length,
    "runtime bytes, SHA256",
    hash("sha256", runtime),
  );

  const { abi, methodIdentifiers } = artifact;
  function take(name) {
    const matches = abi.filter((entry) => entry.name === name);
    assert.equal(matches.length, 1, name);
    return matches[0];
  }
  const legacy = scheme === "A";
  const full = take("publishDA");
  for (const [fn, before, after] of [
    [full, "offset", "groupIndex"],
    [take("publishDACompact"), "totalAndOffset", "totalAndGroupIndex"],
  ]) {
    assert.equal(fn.inputs.length, 3);
    const [, index, proof] = fn.inputs;
    assert.equal(index.name, legacy ? before : after);
    assert.equal(proof.name, legacy ? "rangeProof" : "proof");
    index.name = after;
    proof.name = "proof";
  }
  const param = (name, type, indexed = false) => ({ name, type, internalType: type, indexed });
  const manifest = legacy ? param("manifest", "bytes") : { ...full.inputs[0], indexed: false };
  const published = legacy
    ? [param("offset", "uint32"), param("count", "uint32")]
    : [param("groupIndex", "uint32")];
  for (const [name, args] of [
    ["BatchRegistered", [manifest]],
    ["DAPublished", published],
  ]) {
    const event = take(name);
    assert.deepEqual(event, {
      name,
      type: "event",
      anonymous: false,
      inputs: [param("batchID", "bytes32", true), ...args],
    });
    abi.splice(abi.indexOf(event), 1);
  }
  assert.equal(methodIdentifiers["publishDACompact(bytes32,uint64,bytes32[])"], compactSelector);
  assert.equal(
    methodIdentifiers[
      "publishDA((bytes32,uint96,bytes32,bytes32,bytes32,bytes32,bytes32,bytes32),uint32,bytes32[])"
    ],
    fullSelector,
  );
  return { methodIdentifiers, layout, abi };
}

const word = (value) => Buffer.from(value.toString(16).padStart(64, "0"), "hex");

function checkCall(row, scheme, scenario, compact, n) {
  const data = bytes(row.Data);
  const selector = data.subarray(0, 4).toString("hex");
  assert.equal(selector, compact ? compactSelector : fullSelector);
  const index = BigInt(scheme === "A" ? row.Offset : row.Offset / groupSize);
  const fixed = compact ? 132 : 356;
  assert.ok(row.Proof === null || Array.isArray(row.Proof));
  const proof = row.Proof ?? [];
  assert.equal(data.length, fixed + 32 * proof.length);
  if (compact) {
    assert.deepEqual(data.subarray(36, 68), word((BigInt(n) << 32n) | index));
    assert.deepEqual(data.subarray(68, 100), word(96));
  } else {
    assert.deepEqual(data.subarray(228, 260), bytes(row.Root));
    assert.deepEqual(data.subarray(260, 292), word(index));
    assert.deepEqual(data.subarray(292, 324), word(320));
  }
  assert.deepEqual(data.subarray(fixed - 32, fixed), word(proof.length));
  for (const [i, node] of proof.entries()) {
    const at = fixed + 32 * i;
    assert.deepEqual(data.subarray(at, at + 32), bytes(node));
  }
  if (scheme === "C") {
    assert.ok(proof.length <= 6);
    if (scenario === "maxproof") assert.equal(proof.length, 6);
  }
  assert.equal(
    row.ZeroBytes,
    data.reduce((sum, byte) => sum + Number(byte === 0), 0),
  );
  return data;
}

function checkEvents(row, scheme, data, register, missing) {
  const logs = row.Receipt.logs;
  assert.ok(Array.isArray(logs));
  const legacy = scheme === "A";
  function check(log, topic, expected) {
    assert.equal(log.transactionHash, row.Receipt.transactionHash, "log transactionHash");
    assert.equal(log.blockHash, row.Receipt.blockHash, "log blockHash");
    assert.equal(log.removed, false, "removed log");
    assert.equal(log.address, row.Registry);
    assert.deepEqual(log.topics, [topic, row.BatchID]);
    const payload = bytes(log.data);
    assert.deepEqual(payload, expected);
    return payload.length * gasPerLogDataByte;
  }
  assert.equal(logs.length, missing ? 0 : register ? 2 : 1);
  const gas = { registrationDataGas: 0, publicationDataGas: 0 };
  if (missing) return gas;
  if (register) {
    const manifest = data.subarray(4, 260);
    const event = legacy ? Buffer.concat([word(32), word(256), manifest]) : manifest;
    gas.registrationDataGas = check(logs[0], signatures[scheme].register, event);
  }
  const extent = legacy
    ? Buffer.concat([word(row.Offset), word(row.Count)])
    : word(row.Offset / groupSize);
  gas.publicationDataGas = check(logs.at(-1), signatures[scheme].publish, extent);
  return gas;
}

function schedule(scenario, n) {
  switch (scenario) {
    case "reorg":
      return [
        [0, 6],
        [6, 6],
        [6, 6],
      ];
    case "maxproof":
    case "missing":
      return [[6, 6]];
    case "sparse":
      return [
        [12, 6],
        [0, 6],
      ];
    default:
      return Array.from({ length: Math.ceil(n / groupSize) }, (_, i) => {
        const start = i * groupSize;
        return [start, Math.min(groupSize, n - start)];
      });
  }
}

// The same signed Full call runs as a continuation, then as the first registration.
function checkRetry([, original, retry]) {
  for (const key of [
    "Offset",
    "Count",
    "Hashes",
    "Data",
    "BatchID",
    "Registry",
    "Root",
    "Proof",
    "Nonce",
    "Sender",
  ]) {
    assert.deepEqual(original[key], retry[key], key);
  }
  assert.equal(original.Receipt.transactionHash, retry.Receipt.transactionHash);
  assert.notEqual(original.Receipt.blockHash, retry.Receipt.blockHash);
  assert.equal(original.Receipt.logs.length, 1);
  assert.equal(retry.Receipt.logs.length, 2);
  assert.equal(BigInt(`0x${retry.Bitmap}`), 63n << 6n);
}

const fields = [
  "txs",
  "registration",
  "fullContinuation",
  "compact",
  "total",
  "bytes",
  "zeros",
  "nonzeros",
  "nodes",
  "blob",
  "registrationDataGas",
  "publicationDataGas",
];

// Replay one transaction against the bitmap immediately before its inclusion.
export function checkReceipt(row, { scheme, scenario, ordered, index, prior }) {
  const { Offset: start, Count: count, Receipt: receipt } = row;
  const n = ordered.length;
  const missing = scenario === "missing";
  const compact =
    missing || (index > 0 && scenario !== "reorg" && !(scenario === "competition" && index === 1));
  const register = !missing && prior === 0n;
  assert.match(row.BatchID, hashPattern, "BatchID");
  assert.match(row.Root, hashPattern, "Root");
  assert.match(row.Sender, addressPattern, "Sender");
  assert.match(row.Registry, addressPattern, "Registry");
  assert.ok(Number.isSafeInteger(row.Nonce) && row.Nonce >= 0, "Nonce");
  assert.equal(row.Hashes.length, count);
  assert.deepEqual(row.Hashes, ordered.slice(start, start + count));
  const data = checkCall(row, scheme, scenario, compact, n);
  assert.equal(receipt.type, "0x3");
  assert.equal(receipt.status, missing ? "0x0" : "0x1");
  assert.match(receipt.transactionHash, hashPattern, "transactionHash");
  assert.match(receipt.blockHash, hashPattern, "blockHash");
  const eventGas = checkEvents(row, scheme, data, register, missing);
  const bitmap = missing ? prior : prior | (((1n << BigInt(count)) - 1n) << BigInt(start));
  assert.match(row.Bitmap, /^(?:0|[1-9a-f][0-9a-f]{0,63})$/);
  assert.equal(
    BigInt(`0x${row.Bitmap}`),
    bitmap,
    `${scheme} ${scenario} N=${n} bitmap at ${index}`,
  );
  assert.match(receipt.gasUsed, positiveQuantity, "gasUsed");
  assert.match(receipt.blobGasUsed, positiveQuantity, "blobGasUsed");
  const gas = Number(receipt.gasUsed);
  const blob = Number(receipt.blobGasUsed);
  assert.ok(Number.isSafeInteger(gas) && gas > 0 && gas <= 400000);
  assert.equal(blob, count * gasPerBlob);
  let method = compact ? "compact" : "fullContinuation";
  if (register) method = "registration";
  if (missing) method = "failedCompact";
  const metrics = {
    bytes: data.length,
    zeros: row.ZeroBytes,
    nonzeros: data.length - row.ZeroBytes,
    nodes: row.Proof?.length ?? 0,
    blob,
    ...eventGas,
  };
  return { bitmap, gas, method, metrics };
}

export function costs(items, scheme, scenario, ordered) {
  const n = ordered.length;
  const missing = scenario === "missing";
  const reorg = scenario === "reorg";
  assert.deepEqual(
    items.map(({ Offset, Count }) => [Offset, Count]),
    schedule(scenario, n),
  );
  const totals = Object.fromEntries(fields.map((key) => [key, 0]));
  const details = [];
  let bitmap = 0n;
  for (const [i, row] of items.entries()) {
    if (reorg && i === 2) bitmap = 0n;
    assert.equal(row.BatchID, items[0].BatchID);
    assert.equal(row.Root, items[0].Root);
    const verified = checkReceipt(row, { scheme, scenario, ordered, index: i, prior: bitmap });
    const { method, gas, metrics } = verified;
    bitmap = verified.bitmap;
    const canonical = !reorg || i === 2;
    details.push([
      i,
      row.Offset,
      row.Count,
      method,
      canonical ? "True" : "False",
      gas,
      metrics.blob,
      metrics.bytes,
      metrics.zeros,
      metrics.nonzeros,
      metrics.nodes,
      row.Bitmap,
      row.Receipt.transactionHash,
      metrics.registrationDataGas,
      metrics.publicationDataGas,
    ]);
    if (canonical && !missing) {
      totals.txs++;
      totals[method] += gas;
      totals.total += gas;
      for (const [key, value] of Object.entries(metrics)) totals[key] += value;
    }
  }
  if (scenario === "normal") assert.equal(bitmap, (1n << BigInt(n)) - 1n);
  if (reorg) checkRetry(items);
  return { totals, details };
}

function compare(left, right) {
  assert.equal(left.length, right.length);
  for (const [i, a] of left.entries()) {
    const c = right[i];
    for (const key of ["Offset", "Count", "Hashes", "Bitmap", "Sender", "Registry", "Nonce"]) {
      assert.deepEqual(a[key], c[key], key);
    }
    // A and C share the selector and either 224 Manifest bytes or the metadata commitment.
    const shared = a.Data.startsWith(`0x${fullSelector}`) ? 224 : 32;
    assert.equal(a.Data.slice(0, 10 + 2 * shared), c.Data.slice(0, 10 + 2 * shared));
    const delta = (a.Proof?.length ?? 0) - (c.Proof?.length ?? 0);
    assert.equal((a.Data.length - c.Data.length) / 2, 32 * delta);
    assert.notEqual(a.BatchID, c.BatchID);
    assert.notEqual(a.Root, c.Root);
    // Both logs were checked against their own ABI and the shared call fields above.
    assert.equal(a.Receipt.logs.length, c.Receipt.logs.length);
  }
}

function summarize(batches) {
  assert.deepEqual(settlement("A"), settlement("C"));
  const tx = [
    "fork,upgrades,scenario,n,scheme,sequence,offset,count,path,canonical,execution,blob,bytes,zeros,nonzeros,nodes,bitmap,hash,registrationDataGas,publicationDataGas",
  ];
  const summary = [
    [
      "fork",
      "upgrades",
      "scenario",
      "n",
      ...["A", "C"].flatMap((scheme) => fields.map((field) => `${scheme}_${field}`)),
      "A_minus_C",
      "saving_pct",
    ].join(","),
  ];
  const frozen = [];
  for (const upgrades of [0, 16]) {
    for (const [n, { ordered, id, root }] of batches) {
      const scenarios = ["normal"];
      if (n === 19) scenarios.push("missing", "sparse", "competition");
      if (n === 193) scenarios.push("maxproof");
      if ([133, 193, 255].includes(n)) scenarios.push("reorg");
      for (const scenario of scenarios) {
        const key = [fork, upgrades, scenario, n];
        const [left, right] = ["A", "C"].map((scheme) => {
          const items = read(`receipts/${key.join("-")}-${scheme}.json`);
          const { totals, details } = costs(items, scheme, scenario, ordered);
          for (const row of details) tx.push([...key, scheme, ...row].join(","));
          if (scenario === "reorg" && upgrades === 16) {
            const [, before, after] = items.map((item) => Number(item.Receipt.gasUsed));
            frozen.push(`${scheme} Frozen N=${n}: ${before} -> ${after}`);
          }
          return { items, totals };
        });
        assert.equal(right.items[0].BatchID, id, "C BatchID");
        assert.equal(right.items[0].Root, root, "C root");
        compare(left.items, right.items);
        const a = left.totals;
        const c = right.totals;
        assert.equal(a.blob, c.blob);
        if (scenario === "missing") continue;
        assert.equal(a.registrationDataGas - c.registrationDataGas, 512);
        assert.equal(a.publicationDataGas - c.publicationDataGas, 256 * c.txs);
        const diff = a.total - c.total;
        summary.push(
          [
            ...key,
            ...Object.values(a),
            ...Object.values(c),
            diff,
            decimal((100 * diff) / a.total, 1, 4),
          ].join(","),
        );
      }
    }
  }
  assert.equal(summary.length - 1, 60);
  writeFileSync("transactions.csv", tx.join("\n") + "\n");
  writeFileSync("summary.csv", summary.join("\n") + "\n");
  for (const line of frozen.sort()) console.log(line);
}

if (import.meta.main) {
  const args = process.argv.slice(2);
  assert.ok(
    args.length === 0 || (args.length === 1 && args[0] === "--inputs"),
    "usage: summarize.mjs [--inputs]",
  );
  const batches = inputs();
  if (!args.length) summarize(batches);
}
