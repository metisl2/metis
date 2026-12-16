// Fixed SSZ fields, constructed independently from the Go codec.
const word = (tag) => Buffer.alloc(32, tag);
const numbers = Buffer.alloc(24);
numbers.writeBigUInt64LE(0x0102030405060708n, 0);
numbers.writeBigUInt64LE(0x090an, 8);
numbers.writeBigUInt64LE(0x0b0c0d0en, 16);
const head = Buffer.concat([numbers, word(4), word(5), word(6), word(7)]);
const status = Buffer.concat([word(1), word(2), word(3), head]);
console.log(
  JSON.stringify(
    { status: "0x" + status.toString("hex"), headUpdate: "0x" + head.toString("hex") },
    null,
    2,
  ),
);
