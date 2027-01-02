// Sign the original EIP-1559 RLP, including a deliberately over-wide fee.
// An EVM transaction constructor may narrow or reject it before signing.
import { concatHex, keccak256, numberToHex, toRlp } from "viem";
import { privateKeyToAccount } from "viem/accounts";
import { emit } from "./reference.mjs";

const account = privateKeyToAccount(numberToHex(3, { size: 32 }));
const uint = (v) => (BigInt(v) === 0n ? "0x" : numberToHex(v));
async function sign(cap, nonce = 1, gas = 65000, tip = 1) {
  const fields = [
    uint(761001),
    uint(nonce),
    uint(tip),
    uint(cap),
    uint(gas),
    numberToHex(1, { size: 20 }),
    "0x",
    "0x",
    [],
  ];
  return signFields(2, fields);
}

async function signFields(type, fields, protect = true, zeroR = false) {
  const encode = (items) =>
    type ? concatHex([numberToHex(type, { size: 1 }), toRlp(items)]) : toRlp(items);
  const eip155 = !type && protect;
  const hash = keccak256(encode(eip155 ? [...fields, uint(761001), "0x", "0x"] : fields));
  const sig = await account.sign({ hash });
  const parity = Number.parseInt(sig.slice(130), 16) - 27;
  const raw = encode([
    ...fields,
    uint(parity + (type ? 0 : eip155 ? 35 + 2 * 761001 : 27)),
    zeroR ? "0x" : uint("0x" + sig.slice(2, 66)),
    uint("0x" + sig.slice(66, 130)),
  ]);
  return { hash, raw };
}

const rows = [];
// These names also identify the TestInvalidTransactionA-D request histories.
for (const [name, cap] of [
  ["A", 2n ** 128n - 1n],
  ["B", 2n ** 128n],
  ["C", 2n ** 256n - 1n],
  ["D", 2n ** 256n],
]) {
  const { hash, raw } = await sign(cap);
  const wide = cap >> 256n !== 0n;
  rows.push({
    name,
    cap: cap.toString(),
    hash,
    raw,
    first: wide ? "fee width" : "nonce",
    missingSender: wide ? "fee width" : "unproven",
  });
}
// With DA price 1 and an empty call, the transfer to OperationsVault is 128.
const ordering = [];
for (const [name, balance, nonce, gas, tip, cap, first] of [
  ["balance before nonce", 127, 1, 2 ** 32, 1, 2, "DA balance"],
  ["nonce before gas limit", 200000, 1, 2 ** 32, 1, 2, "nonce"],
  ["nonce before tip", 200000, 1, 65000, 3, 2, "nonce"],
  ["gas limit overflow", 200000, 0, 2 ** 32, 1, 2, "transaction total gas limit exceeded"],
  ["gas limit before tip", 200000, 0, 2 ** 32, 3, 2, "transaction total gas limit exceeded"],
  ["tip above cap", 200000, 0, 65000, 3, 2, "tip above cap"],
  ["fee below base", 200000, 0, 65000, 0, 0, "fee below base"],
  ["purchase short by one", 130127, 0, 65000, 1, 2, "gas purchase"],
  ["exact purchase", 130128, 0, 65000, 1, 2, "valid"],
  // Amsterdam charges 12000 for the sender and 3000 for this recipient.
  ["below intrinsic", 200000, 0, 14999, 1, 2, "intrinsic gas"],
  ["exact intrinsic", 200000, 0, 15000, 1, 2, "valid"],
  ["below legacy intrinsic", 200000, 0, 20999, 1, 2, "valid"],
]) {
  ordering.push({
    name,
    ...(await sign(cap, nonce, gas, tip)),
    balance,
    first,
    debit: balance < 128 ? 0 : 128,
    ...(first === "intrinsic gas" && { gasDebit: gas * 2 }),
  });
}
// A wide fee keeps the original sender and reaches the same pre-checks
// even when the remaining transaction shape fits a narrower host type.
const destination = numberToHex(1, { size: 20 });
const chain = uint(761001);
const wide = uint(2n ** 128n);
const maximum = uint(2n ** 256n - 1n);
const one = uint(1);
const two = uint(2);
const empty = "0x";
const call = [uint(65000), destination, empty, empty];
const dynamic = [chain, empty, one, two, ...call, []];
for (const [name, type, fields, first, debit, protect] of [
  ["unprotected legacy", 0, [empty, two, ...call], "valid", 128, false],
  ["protected legacy", 0, [empty, two, ...call], "valid", 128],
  ["wide unprotected legacy", 0, [one, wide, ...call], "nonce", 128, false],
  ["wide protected legacy", 0, [one, wide, ...call], "nonce", 128],
  ["wide EIP-2930", 1, [chain, one, maximum, ...call, []], "nonce", 128],
  ["wide EIP-1559", 2, [chain, empty, one, maximum, ...call, []], "gas purchase", 128],
  ["wide EIP-7702", 4, [chain, one, one, wide, ...call, [], []], "nonce", 128],
  ["empty authorizations", 4, [...dynamic, []], "empty authorization list", 128],
  ["wrong chain", 2, [uint(761002), ...dynamic.slice(1)], "chain ID", 0],
  ["disabled blob", 3, [...dynamic, one, ["0x01" + "00".repeat(31)]], "unsupported type", 0],
  // One zero byte costs four gas intrinsically but 64 at the Amsterdam floor.
  [
    "below calldata floor",
    2,
    [chain, empty, one, two, uint(15063), destination, empty, "0x00", []],
    "floor gas",
    129,
  ],
  [
    "exact calldata floor",
    2,
    [chain, empty, one, two, uint(15064), destination, empty, "0x00", []],
    "valid",
    129,
  ],
]) {
  ordering.push({
    name,
    ...(await signFields(type, fields, protect)),
    balance: 200000,
    first,
    debit,
    ...(first === "floor gas" && { gasDebit: 15063 * 2 }),
  });
}
// A canonical typed envelope can fail both chain selection and signature
// recovery. The same chain check precedes full-width fee conversion.
for (const [name, network, cap, v, r, first] of [
  ["chain before signature", uint(761002), two, empty, empty, "chain ID"],
  ["chain before fee width", uint(761002), uint(2n ** 256n), empty, empty, "chain ID"],
  ["chain before parity", uint(761002), two, two, one, "chain ID"],
  ["oversized chain ID", uint(2n ** 64n), two, empty, one, "chain ID"],
  ["invalid parity", chain, two, two, one, "transaction signature"],
  ["oversized signature", chain, two, one, uint(2n ** 256n), "transaction encoding"],
  ["encoding before chain", uint(761002), two, empty, uint(2n ** 256n), "transaction encoding"],
]) {
  const fields = [network, empty, one, cap, ...call, []];
  const raw = concatHex(["0x02", toRlp([...fields, v, r, empty])]);
  ordering.push({
    name,
    hash: keccak256(concatHex(["0x02", toRlp(fields)])),
    raw,
    balance: 200000,
    first,
    debit: 0,
  });
}
// Geth derives a protected legacy network from the full V scalar.
const legacy = [empty, two, ...call];
for (const [name, v, first] of [
  ["wide legacy chain ID", 2n ** 192n + 35n, "chain ID"],
  ["invalid legacy parity", 0, "transaction signature"],
]) {
  const raw = toRlp([...legacy, uint(v), one, empty]);
  const hash = keccak256(toRlp(v ? [...legacy, uint(2n ** 191n), empty, empty] : legacy));
  ordering.push({ name, hash, raw, balance: 200000, first, debit: 0 });
}
// Sign the original wide fields directly. All but the last two failures
// precede the first sender read. The two purchases cannot fit in uint256.
const overflow = uint(2n ** 256n);
for (const [name, network, tip, cap, value, first, zeroR] of [
  ["257 bit tip precedes tip above cap", chain, overflow, two, empty, "tip width"],
  ["257 bit value precedes DA debit", chain, one, two, overflow, "value width"],
  ["257 bit chain at decode", overflow, one, two, empty, "transaction encoding"],
  ["signature before value width", chain, one, two, overflow, "transaction signature", true],
  ["fee width before tip and value", chain, overflow, overflow, overflow, "fee width"],
  ["purchase plus value overflows", chain, one, two, maximum, "gas purchase"],
  ["gas times cap overflows", chain, one, maximum, empty, "gas purchase"],
]) {
  const fields = [network, empty, tip, cap, uint(65000), destination, value, empty, []];
  ordering.push({
    name,
    ...(await signFields(2, fields, true, zeroR)),
    balance: 200000,
    first,
    debit: first === "gas purchase" ? 128 : 0,
  });
}
// Keep the long run of zero bytes implicit. Both consumers insert it
// between prefix and suffix before decoding and verifying the signature.
for (const zeroInitcode of [131072, 131073]) {
  const data = "00".repeat(zeroInitcode);
  const fields = [chain, empty, one, two, uint(10000000), empty, empty, "0x" + data, []];
  const { hash, raw } = await signFields(2, fields);
  const offset = raw.indexOf(data);
  if (offset < 0) throw new Error("missing initcode");
  ordering.push({
    name: "initcode bytes " + zeroInitcode,
    hash,
    prefix: raw.slice(0, offset),
    zeroInitcode,
    suffix: "0x" + raw.slice(offset + data.length),
    balance: 30000000,
    first: zeroInitcode === 131072 ? "valid" : "initcode length",
    debit: 128 + zeroInitcode,
  });
}
const lastNonce = 2n ** 64n - 1n;
ordering.push({
  name: "account nonce exhausted",
  ...(await sign(2, lastNonce)),
  stateNonce: lastNonce.toString(),
  balance: 200000,
  first: "nonce",
  debit: 128,
});
// A zero-value call to another address costs 15,000 base gas. Amsterdam
// charges 64 floor gas per calldata byte even when every byte is zero.
const floorCap = [261909, 261910].map((zeroBytes) => {
  const floor = 15000 + 64 * zeroBytes;
  return { zeroBytes, gas: 17000000, floor, first: floor > 2 ** 24 ? "floor gas" : "valid" };
});
emit({ chain: 761001, baseFee: 1, sender: account.address, nonce: 0, rows, ordering, floorCap });
