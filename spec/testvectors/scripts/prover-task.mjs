import { emit, keccak, uintLE } from "./reference.mjs";

const field = (n) => Buffer.alloc(32, n);
const hex = (bytes) => "0x" + bytes.toString("hex");
const digest = (data) => Buffer.from(keccak(data), "hex");
const domain = (label) => digest(Buffer.from(label));
const fixed = [
  field(1),
  field(2),
  uintLE(1, 4),
  uintLE(17, 8),
  uintLE(19, 8),
  ...[4, 5, 6, 7, 8, 9].map(field),
  uintLE(280, 4),
];
const inputs = Buffer.concat([...fixed, ...[10, 11, 12, 13].map(field)]);
const [program, vk, format] = [14, 15, 16].map(field);
const kind = 7;
const input = digest(Buffer.concat([domain("METIS_PROVER_INPUT_V1"), vk, format, inputs]));
const taskID = digest(Buffer.concat([domain("METIS_TASK_ID_V1"), Buffer.of(kind), program, input]));
emit({
  format: hex(format),
  inputs: hex(inputs),
  kind,
  program: hex(program),
  taskID: hex(taskID),
  vk: hex(vk),
});
