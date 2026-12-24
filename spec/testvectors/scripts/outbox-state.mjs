import { toRlp } from "viem";
import { emit, keccak, pair, uintLE } from "./reference.mjs";

const network = Buffer.alloc(32, 0x36);
const namespace = uintLE(21, 2);
const hex = (b) => b.toString("hex");
function tagged(label, ...fields) {
  const tag = Buffer.alloc(32);
  tag.write("METIS_STATE_" + label);
  return Buffer.from(keccak(Buffer.concat([tag, ...fields])), "hex");
}
const path = tagged("KEY", network, namespace);
const empties = [tagged("EMPTY", network)];
for (let level = 0; level < 256; level++) {
  empties.push(tagged("NODE", empties[level], empties[level]));
}
function checkpoint(identity, root, count) {
  const valueRoot = pair(pair(identity, root), pair(uintLE(count, 32), Buffer.alloc(32)));
  const leaf = tagged("LEAF", path, namespace, uintLE(1, 2), valueRoot);
  let tip = leaf;
  let index = BigInt("0x" + hex(path));
  for (const sibling of empties.slice(0, 256)) {
    tip = index & 1n ? tagged("NODE", sibling, tip) : tagged("NODE", tip, sibling);
    index >>= 1n;
  }
  return {
    identity: hex(identity),
    root: hex(root),
    count,
    valueRoot: hex(valueRoot),
    treeRoot: hex(tip),
  };
}
const domain = Buffer.alloc(32, 0x11);
const root = Buffer.alloc(32, 0x22);
emit({
  network: hex(network),
  path: hex(path),
  absent: hex(empties[256]),
  frontier: toRlp([
    [["0x" + hex(path), "0x" + hex(empties[0]), "0x"]],
    "0x" + "00".repeat(32),
    "0x",
  ]).slice(2),
  cases: [
    checkpoint(domain, Buffer.alloc(32), 0),
    checkpoint(domain, root, 0x010203040506),
    checkpoint(Buffer.alloc(32, 0x12), root, 0x010203040506),
    checkpoint(domain, Buffer.alloc(32, 0x23), 0x010203040506),
  ],
});
