// Pack a Solidity-exported top-up and independently encoded cancellation cases.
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
const cancelWords = [
  word("METIS_REQUEST_KEY_REVEAL"),
  ...[1, 2, 16, 0, 3, 0, 0, 1, 1, 0, 0, 0, 0, 0, 0].map(word),
];
const cancel = (...replacements) => {
  const words = [...cancelWords];
  for (const [index, value] of replacements) words[index] = word(value);
  return pack("0x" + words.join(""));
};
const badCancel = (name, index, value) => [
  name,
  cancel([index, value]),
  "noncanonical key request cancellation",
];
const valid = pack(item);
const cases = [
  ["valid top-up", valid, "", { sequence: 1, kind: 0, amount: 100, values: [0, 0, 0, 0, 0] }],
  [
    "applicant cancellation",
    cancel(),
    "",
    { sequence: 2, kind: 16, amount: 0, values: [1, 0, 0, 0, 0] },
  ],
  [
    "owner cancellation",
    cancel([10, 1]),
    "",
    { sequence: 2, kind: 16, amount: 0, values: [1, 1, 0, 0, 0] },
  ],
  badCancel("zero cancellation target", 9, 0),
  badCancel("non-prior cancellation target", 9, 2),
  badCancel("invalid cancellation owner marker", 10, 2),
  badCancel("zero cancellation applicant", 5, 0),
  badCancel("nonzero cancelled entity", 4, 1),
  badCancel("nonzero cancellation recipient", 6, 1),
  badCancel("nonzero cancellation amount", 7, 1),
  badCancel("nonzero cancellation beneficiary", 14, 1),
  badCancel("nonzero cancellation KeyID", 15, 1),
  ...[11, 12, 13].map((index) => badCancel("unused cancellation word " + index, index, 1)),
  ["outer trailing word", valid + "00".repeat(32), "noncanonical Hub prefix"],
  ["inner trailing word", pack(item + "00".repeat(32)), "invalid Hub item length"],
  ["unknown kind", cancel([3, 17]), "unsupported or noncanonical Hub request"],
  [
    "retired current schema",
    cancel([0, "METIS_REQUEST_CURRENT"]),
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
