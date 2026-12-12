// Pack a Solidity-exported top-up and independently encoded unsupported kinds.
import { readFileSync, writeFileSync } from "node:fs";
import { gzipSync, gunzipSync } from "node:zlib";
import { decodeAbiParameters, encodeAbiParameters, parseAbiParameters } from "viem";

const history = new URL("../requests/TestNativePayments.json.gz", import.meta.url);
const raw = JSON.parse(gunzipSync(readFileSync(history))).Steps[0].Requests[0];
const prefix = parseAbiParameters("bytes[]");
const [[exportedTopUp]] = decodeAbiParameters(prefix, "0x" + raw.slice(4));
const pack = (...items) => encodeAbiParameters(prefix, [items]);
const word = (value) =>
  typeof value === "string"
    ? Buffer.from(value, "ascii").toString("hex").padEnd(64, "0")
    : BigInt(value).toString(16).padStart(64, "0");
const item = "0x" + word("METIS_REQUEST_KEY_REVEAL") + exportedTopUp.slice(66);
const withKind = (kind) => pack(item.slice(0, 2 + 3 * 64) + word(kind) + item.slice(2 + 4 * 64));
const valid = pack(item);
const cases = [
  ["valid top-up", valid, "", { sequence: 1, kind: 0, amount: 100, values: [0, 0, 0, 0, 0] }],
  ["removed request kind", withKind(16), "unsupported or noncanonical Hub request"],
  ["outer trailing word", valid + "00".repeat(32), "noncanonical Hub prefix"],
  ["inner trailing word", pack(item + "00".repeat(32)), "invalid Hub item length"],
  ["unknown kind", withKind(17), "unsupported or noncanonical Hub request"],
  [
    "retired current schema",
    pack("0x" + word("METIS_REQUEST_CURRENT") + item.slice(66)),
    "unsupported or noncanonical Hub request",
  ],
  ["oversized item", pack("0x" + "00".repeat(513)), "invalid Hub item length"],
  ["17 items", pack(...Array(17).fill("0x")), "oversized Hub prefix"],
  ["one byte over budget", "0x" + "00".repeat(9281), "hub output exceeds byte budget"],
];
writeFileSync(
  new URL("../hub-prefix.json.gz", import.meta.url),
  gzipSync(
    JSON.stringify(cases.map(([name, data, error, request]) => ({ name, data, error, request }))),
  ),
);
