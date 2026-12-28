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

async function signFields(type, fields, protect = true) {
  const encode = (items) =>
    type ? concatHex([numberToHex(type, { size: 1 }), toRlp(items)]) : toRlp(items);
  const eip155 = !type && protect;
  const hash = keccak256(encode(eip155 ? [...fields, uint(761001), "0x", "0x"] : fields));
  const sig = await account.sign({ hash });
  const parity = Number.parseInt(sig.slice(130), 16) - 27;
  const raw = encode([
    ...fields,
    uint(parity + (type ? 0 : eip155 ? 35 + 2 * 761001 : 27)),
    uint("0x" + sig.slice(2, 66)),
    uint("0x" + sig.slice(66, 130)),
  ]);
  return { hash, raw };
}

const rows = [];
for (const cap of [2n ** 128n - 1n, 2n ** 128n, 2n ** 256n - 1n, 2n ** 256n]) {
  const { hash, raw } = await sign(cap);
  const wide = cap >> 256n !== 0n;
  rows.push({
    cap: cap.toString(),
    hash,
    raw,
    first: wide ? "fee-width" : "nonce",
    missingSender: wide ? "fee-width" : "unproven",
  });
}
// With DA price 1 and an empty call, the transfer to OperationsVault is 128.
const ordering = [];
for (const [balance, nonce, gas, tip, cap, first] of [
  [127, 1, 2 ** 32, 1, 2, "DA balance"],
  [200000, 1, 2 ** 32, 1, 2, "nonce"],
  [200000, 1, 65000, 3, 2, "nonce"],
  [200000, 0, 2 ** 32, 1, 2, "transaction total gas limit exceeded"],
  [200000, 0, 65000, 3, 2, "tip above cap"],
  [200000, 0, 65000, 0, 0, "fee below base"],
  [130127, 0, 65000, 1, 2, "gas purchase"],
  [130128, 0, 65000, 1, 2, "valid"],
  // Amsterdam charges 12000 for the sender and 3000 for this recipient.
  [200000, 0, 14999, 1, 2, "intrinsic gas"],
  [200000, 0, 15000, 1, 2, "valid"],
  [200000, 0, 20999, 1, 2, "valid"],
]) {
  ordering.push({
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
for (const [type, fields, first, debit, protect] of [
  [0, [empty, two, ...call], "valid", 128, false],
  [0, [empty, two, ...call], "valid", 128],
  [0, [one, wide, ...call], "nonce", 128, false],
  [0, [one, wide, ...call], "nonce", 128],
  [1, [chain, one, maximum, ...call, []], "nonce", 128],
  [2, [chain, empty, one, maximum, ...call, []], "gas purchase", 128],
  [4, [chain, one, one, wide, ...call, [], []], "nonce", 128],
  [4, [...dynamic, []], "empty authorization list", 128],
  [2, [uint(761002), ...dynamic.slice(1)], "chain ID", 0],
  [3, [...dynamic, one, ["0x01" + "00".repeat(31)]], "unsupported type", 0],
  // One zero byte costs four gas intrinsically but 64 at the Amsterdam floor.
  [2, [chain, empty, one, two, uint(15063), destination, empty, "0x00", []], "floor gas", 129],
  [2, [chain, empty, one, two, uint(15064), destination, empty, "0x00", []], "valid", 129],
]) {
  ordering.push({
    ...(await signFields(type, fields, protect)),
    balance: 200000,
    first,
    debit,
    ...(first === "floor gas" && { gasDebit: 15063 * 2 }),
  });
}
// A canonical typed envelope can fail both chain selection and signature
// recovery. The same chain check precedes full-width fee conversion.
for (const [network, cap, v, r, first] of [
  [uint(761002), two, empty, empty, "chain ID"],
  [uint(761002), uint(2n ** 256n), empty, empty, "chain ID"],
  [uint(761002), two, two, one, "chain ID"],
  [uint(2n ** 64n), two, empty, one, "chain ID"],
  [chain, two, two, one, "transaction signature"],
  [chain, two, one, uint(2n ** 256n), "transaction encoding"],
  [uint(761002), two, empty, uint(2n ** 256n), "transaction encoding"],
]) {
  const fields = [network, empty, one, cap, ...call, []];
  const raw = concatHex(["0x02", toRlp([...fields, v, r, empty])]);
  ordering.push({
    hash: keccak256(concatHex(["0x02", toRlp(fields)])),
    raw,
    balance: 200000,
    first,
    debit: 0,
  });
}
// Geth derives a protected legacy network from the full V scalar.
const legacy = [empty, two, ...call];
for (const [v, first] of [
  [2n ** 192n + 35n, "chain ID"],
  [0, "transaction signature"],
]) {
  const raw = toRlp([...legacy, uint(v), one, empty]);
  const hash = keccak256(toRlp(v ? [...legacy, uint(2n ** 191n), empty, empty] : legacy));
  ordering.push({ hash, raw, balance: 200000, first, debit: 0 });
}
// A zero-value call to another address costs 15,000 base gas. Amsterdam
// charges 64 floor gas per calldata byte even when every byte is zero.
const floorCap = [261909, 261910].map((zeroBytes) => {
  const floor = 15000 + 64 * zeroBytes;
  return { zeroBytes, gas: 17000000, floor, first: floor > 2 ** 24 ? "floor gas" : "valid" };
});
emit({ chain: 761001, baseFee: 1, sender: account.address, nonce: 0, rows, ordering, floorCap });
