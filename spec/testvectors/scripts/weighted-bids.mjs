// Independent arithmetic reference. Inputs are frozen offers, after signature
// verification. Eligibility, budget, scores and ties are recomputed below.
import { writeFileSync } from "node:fs";
import { keccak256 } from "viem";

const le64 = (n) => {
  const bytes = Buffer.alloc(8);
  bytes.writeBigUInt64LE(BigInt(n));
  return bytes;
};
const tie = (parent, height, index) =>
  keccak256(Buffer.concat([Buffer.from("METIS_BID_TIE_V1"), parent, le64(height), le64(index)]));
const cases = [];
function sample(Name, bids, { cap = 10000, boost = 2000, height = 17, parent = 7 } = {}) {
  const parentBytes = Buffer.alloc(32, parent);
  const MinBond = 1000;
  const MaxBid = 200;
  const rows = bids.map(([Index, Active, Amount, BidBalance = 200]) => {
    const Valid = Active >= MinBond && Amount <= MaxBid && Amount <= BidBalance;
    const span = BigInt(cap - MinBond);
    const Score = Valid
      ? String(
          BigInt(Amount) *
            (10000n * span + BigInt(boost) * BigInt(Math.min(Active, cap) - MinBond)),
        )
      : "";
    const TieHash = tie(parentBytes, height, Index);
    return { Index, Active, BidBalance, Amount, Valid, Score, TieHash };
  });
  // Sort a copy for the oracle only. Protocol implementations use a single scan.
  const valid = rows
    .filter((r) => r.Valid)
    .sort(
      (a, b) =>
        Number(BigInt(b.Score) - BigInt(a.Score)) ||
        b.Amount - a.Amount ||
        (a.TieHash < b.TieHash ? -1 : a.TieHash > b.TieHash ? 1 : a.Index - b.Index),
    );
  const best = valid[0];
  const top = valid.filter((b) => b.Score === best.Score);
  cases.push({
    Name,
    ParentBlockID: "0x" + parentBytes.toString("hex"),
    Height: height,
    MinBond,
    MaxBid,
    MaxBondGwei: cap,
    MaxBondBoostBPS: boost,
    Bids: rows,
    Found: !!best,
    Winner: best?.Index ?? 0,
    Paid: best?.Amount ?? 0,
    Comparisons: Math.max(0, valid.length - 1),
    ScoreCount: top.length,
    AmountCount: top.filter((b) => b.Amount === best.Amount).length,
  });
}
const standard = [
  [0, 1000, 100],
  [2, 3000, 98],
  [17, 5000, 95],
  [64, 10000, 90],
];
sample("weighted", standard);
sample("capped", [...standard.slice(0, 3), [64, 28000, 90]]);
sample("larger cap", standard, { cap: 20000 });
sample("disabled boost", standard, { boost: 0 });
sample("equal score", [[0, 1000, 108], ...standard.slice(1)]);
sample("hash tie", [
  [64, 20000, 100],
  [0, 10000, 100],
]);
sample("zero balance", [[0, 1500, 0, 0]]);
sample("positive beats zero", [
  [64, 10000, 0],
  [0, 1000, 1],
]);
sample("no valid bid", [
  [0, 999, 0],
  [1, 1000, 201, 201],
  [2, 1000, 1, 0],
]);
sample("empty", []);
sample("discard invalid", [
  [64, 10000, 90, 89],
  [0, 1000, 100, 100],
]);
sample("tiny difference", [
  [0, 1000, 1],
  [2, 1001, 1],
]);
sample("reset earlier tie", [
  [0, 1000, 50],
  [2, 1000, 50],
  [17, 1000, 51],
]);
for (const price of [83, 84])
  sample("boundary " + price, [
    [0, 1000, 100],
    [64, 10000, price],
  ]);
const full = Array.from({ length: 64 }, (_, i) => [i, 1000 + i, 200]);
sample("full unique", full);
sample("full capped", full, { cap: 1060 });
sample("full disabled", full, { boost: 0 });
sample(
  "full zero",
  full.map(([i, active]) => [i, active, 0]),
);
sample("new parent", full, { boost: 0, parent: 8 });
sample("next height", full, { boost: 0, height: 18 });
writeFileSync(
  new URL("../weighted-bids.json", import.meta.url),
  JSON.stringify(cases, null, 2) + "\n",
);
