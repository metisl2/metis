import { execFileSync } from "node:child_process";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { bytesToHex, fromRlp } from "viem";
import { goCommand } from "../go-command.mjs";
import { parseProtocolJSON } from "./protocol-json.mjs";

export function nativeAccepted(work, id, checkpoint, collectWait) {
  return parseProtocolJSON(
    execFileSync(
      ...goCommand(process.env.METIS_DA_BIN, "./cmd/metis-da", [
        "settlement",
        "verify-registration",
        "--work",
        work,
        "--checkpoint-id",
        checkpoint,
        "--accepted-id",
        id,
        ...(collectWait ? ["--collect", "--wait", collectWait] : []),
      ]),
    ),
  );
}

// Check every matching candidate independently. A missing or damaged opening
// under one checkpoint does not invalidate the others.
export function verifiedCheckpoint(work, id) {
  // The earliest authenticated cut is the one least likely to include a
  // later Accepted. A digest's lexical order says nothing about L1 time.
  let earliest;
  const errors = [];
  for (const file of readdirSync(join(work, "accepted-finality")).sort()) {
    if (!file.startsWith(id + ".") || !file.endsWith(".evidence.json")) continue;
    const checkpoint = file.split(".")[1];
    try {
      nativeAccepted(work, id, checkpoint);
      const opening = parseProtocolJSON(readFileSync(join(work, "accepted-finality", file)));
      const height = BigInt(fromRlp(opening.History.ExecutionRLP)[8]);
      if (!earliest || height < earliest.height) earliest = { height, checkpoint };
    } catch (error) {
      errors.push(error);
    }
  }
  if (earliest) return earliest.checkpoint;
  throw new AggregateError(errors, "no authenticated checkpoint for " + id);
}

// A successor's witness records the complete installed parent, including
// consensus-only heights and the canonical empty encoding of E0.
export function witnessHead(work, height) {
  const [[h, e, time, BlockID, ConsensusRoot, ExecutionHash, ExecutionRoot]] = fromRlp(
    bytesToHex(readFileSync(join(work, "history", height + 1 + ".witness.rlp"))),
  );
  const number = (v) => Number(BigInt(v === "0x" ? 0 : v));
  return {
    H: number(h),
    E: number(e),
    Time: number(time),
    BlockID,
    ConsensusRoot,
    ExecutionHash,
    ExecutionRoot,
  };
}
