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
const withKind = (kind, changes = {}) => {
  const words = item.slice(2).match(/.{64}/g);
  words[3] = word(kind);
  for (const [i, value] of Object.entries(changes)) words[i] = word(value);
  return pack("0x" + words.join(""));
};
const valid = pack(item);
const cases = [
  ["valid top-up", valid, "", { sequence: 1, kind: 0, amount: 100, values: [0, 0, 0, 0, 0] }],
  ...[16, 17].map((kind) => [
    "new kind " + kind,
    withKind(kind),
    "",
    { sequence: 1, kind, amount: 100, values: [0, 0, 0, 0, 0] },
  ]),
  [
    "force removal",
    withKind(18, { 6: 0, 7: 0 }),
    "",
    { sequence: 1, kind: 18, amount: 0, values: [0, 0, 0, 0, 0] },
  ],
  ["funded removal", withKind(18), "unsupported or noncanonical Hub request"],
  ["diverted deposit", withKind(16, { 6: 1 }), "unsupported or noncanonical Hub request"],
  ["missing recipient", withKind(17, { 6: 0 }), "unsupported or noncanonical Hub request"],
  ["zero withdrawal", withKind(2, { 7: 0 }), "unsupported or noncanonical Hub request"],
  ["invalid Treasury", withKind(1, { 6: 0 }), "unsupported or noncanonical Hub request"],
  ["unused payload", withKind(0, { 13: 1 }), "unsupported or noncanonical Hub request"],
  ["removed request kind 3", withKind(3), "unsupported or noncanonical Hub request"],
  ["removed request kind 4", withKind(4), "unsupported or noncanonical Hub request"],
  ["outer trailing word", valid + "00".repeat(32), "noncanonical Hub prefix"],
  ["inner trailing word", pack(item + "00".repeat(32)), "invalid Hub item length"],
  ["unknown kind", withKind(19), "unsupported or noncanonical Hub request"],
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
