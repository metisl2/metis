// Arithmetic for one authenticated pair of states. All amounts are integers
// in the underlying token's smallest units, with no cross-token conversion.
import assert from "node:assert/strict";
import { bridgeStatus } from "@metisl2/sdk/bridge";
import { concatHex, keccak256, zeroHash } from "viem";
import bridge from "../../spec/protocol/bridge.json" with { type: "json" };

const standardKind = bridge.assetKind.indexOf("Standard");
const legacyKind = bridge.assetKind.indexOf("Legacy");

export function epochRoot(leaves) {
  let row = leaves;
  while (row.length > 1) {
    const parent = [];
    for (let i = 0; i < row.length; i += 2)
      parent.push(i + 1 === row.length ? row[i] : keccak256(concatHex([row[i], row[i + 1]])));
    row = parent;
  }
  return row[0] ?? zeroHash;
}

const sendStatus = { enabled: 1n, closed: 2n, paused: 3n };

export function classify({ nonce, count, debit, result, route }) {
  assert(debit === 1n || debit === 2n, "missing or invalid source debit");
  const sourceCutoff = route >> 8n;
  assert(
    nonce >= 0n &&
      nonce < count &&
      count < 1n << 64n &&
      (route === sendStatus.enabled ||
        route === sendStatus.paused ||
        ((route & 255n) === sendStatus.closed && nonce < sourceCutoff && sourceCutoff <= count)),
    "invalid source route or cutoff",
  );
  const code = Number(result & 255n),
    cutoff = result >> 8n;
  assert(Object.values(bridgeStatus).includes(code), "unknown delivery result");
  if (code === bridgeStatus.cancelledByRetirement)
    assert(
      cutoff === sourceCutoff && (route & 255n) === sendStatus.closed,
      "retirement differs from source cutoff",
    );
  else assert.equal(cutoff, 0n, "unexpected result high bits");
  const cancelled =
    code === bridgeStatus.cancelledByRecipient || code === bridgeStatus.cancelledByRetirement;
  if (debit === 2n) {
    assert(cancelled, "refund without cancellation");
    return "paid";
  }
  if (cancelled) return "unpaid-refund";
  if (code === bridgeStatus.succeeded) return "delivered";
  if (code === bridgeStatus.disabled) return "disabled";
  return "in-flight";
}

// Add every distinct inherited token before looking up selected registrations.
// Several generations can be bound to the same representation.
export function aggregate({ representations, backing, messages }) {
  const byToken = new Map();
  const owners = new Map();
  for (const { token, actual, excluded = 0n, locked } of backing) {
    assert(!byToken.has(token), "duplicate backing");
    assert(actual >= 0n && excluded >= 0n && excluded <= actual, "invalid backing attribution");
    const attributable = actual - excluded;
    const B = locked === undefined || locked > attributable ? attributable : locked;
    assert(B >= 0n);
    byToken.set(token, {
      token,
      actual,
      excluded,
      locked,
      bookDifference: locked === undefined ? undefined : attributable - locked,
      B,
      R: 0n,
      P_EM: 0n,
      P_ME: 0n,
      representations: [],
    });
  }
  for (const { token, asset, supply } of representations) {
    assert(typeof supply === "bigint" && supply >= 0n, "missing or invalid representation supply");
    const entry = byToken.get(token);
    assert(entry, "missing backing opening");
    const owner = owners.get(asset);
    if (owner) {
      assert(
        owner.token === token && owner.supply === supply,
        "conflicting representation identity or supply",
      );
      continue;
    }
    owners.set(asset, { token, supply });
    entry.R += supply;
    entry.representations.push({ asset, supply });
  }
  for (const { token, direction, amount, status } of messages) {
    const row = byToken.get(token);
    assert(row && row.representations.length, "unknown liability");
    assert(amount > 0n && (direction === 0 || direction === 1), "invalid message principal");
    if (status === "delivered" || status === "paid") continue;
    assert(["in-flight", "disabled", "unpaid-refund"].includes(status), "unclassified message");
    if (direction === 0) row.P_EM += amount;
    else row.P_ME += amount;
  }
  return [...byToken.values()].map((row) => {
    assert(row.representations.length, "missing representation inventory");
    const margin = row.B - row.R - row.P_EM - row.P_ME;
    return { ...row, margin, solvent: margin >= 0n };
  });
}

// Approval is per generation, while responsibility is per underlying. A cut
// can precede activation. If it contains principal movements, each approved
// generation must already be installed on both chains.
export function checkLegacyInventory(
  migration,
  inventory,
  registrations,
  assets,
  messages,
  commitments,
) {
  const pairs = migration?.PreservedTokens ?? [];
  const preserved = new Map(pairs.map((p) => [p.L2Asset.toLowerCase(), p.L1Token.toLowerCase()]));
  assert.equal(preserved.size, pairs.length, "duplicate historical contract");
  const reserved = new Set(preserved.values());
  const entries = migration?.AssetApprovals ?? [];
  assert.equal(commitments.length, entries.length, "incomplete approval commitments");
  const approved = new Set(commitments);
  // A preserved pair can be pending. Every inherited registration observed on
  // either chain must also have an authenticated leaf, even before activation.
  for (const chain of registrations) {
    for (const [c, { kind, registration: r }] of chain) {
      const token = r.l1Token.toLowerCase(),
        asset = r.l2Asset.toLowerCase();
      if (kind === legacyKind || reserved.has(token) || preserved.has(asset)) {
        assert(
          kind === legacyKind && preserved.get(asset) === token,
          "registration substitutes a historical token",
        );
        assert.equal(
          r.directions,
          bridge.legacyERC20.directions,
          "historical token lacks a direction",
        );
      }
      if (migration && kind !== standardKind)
        assert(approved.has(c), "registration outside the frozen approval domain");
    }
  }
  const inherited = (inventory.Tokens ?? []).map((t) => ({
    token: t.L1Token.toLowerCase(),
    asset: t.L2Asset.toLowerCase(),
    supply: BigInt(t.Supply),
    approvals: [],
  }));
  for (const row of inherited) {
    assert.equal(preserved.get(row.asset), row.token, "historical pair differs");
    preserved.delete(row.asset);
  }
  assert.equal(preserved.size, 0, "incomplete inherited representation inventory");
  const approvals = [];
  for (const [index, { Registration: r, Funding: f }] of entries.entries()) {
    const token = r.L1Token.toLowerCase(),
      asset = r.L2Asset.toLowerCase();
    const row = assets.find((a) => a.token === token);
    assert(
      row?.representations.some((a) => a.asset === asset),
      "missing approved representation",
    );
    const expected = commitments[index];
    const matches = registrations.map((chain) => chain.get(expected));
    for (const { registration: d, commitment } of matches.filter(Boolean)) {
      assert.equal(commitment, expected, "registration outside the frozen approval domain");
      assert(
        d.l1Token.toLowerCase() === token &&
          d.l2Asset.toLowerCase() === asset &&
          d.generation === r.Generation &&
          d.decimals === r.Decimals &&
          d.directions === r.Directions &&
          d.l1CodeHash === r.L1CodeHash &&
          d.l2CodeHash === r.L2CodeHash,
        "registration differs from inherited approval",
      );
    }
    const moved = messages.some((m) => m.token === token);
    if (moved) assert(matches.every(Boolean), "principal moved before all inherited registrations");
    // Preserve a measured deficit in the final report. Treat an otherwise
    // solvent but unauthorized opening as incomplete approval evidence.
    else if (row.B >= row.R) {
      assert(row.R <= BigInt(f.TotalLiability), "opening supply exceeds approved liability");
      assert(row.B >= BigInt(f.AttributableBacking), "opening custody below approved attribution");
    }
    const approval = {
      token,
      asset,
      generation: r.Generation,
      commitment: expected,
      approvedLiability: BigInt(f.TotalLiability),
      approvedBacking: BigInt(f.AttributableBacking),
      ethereum: matches[0]?.commitment ?? null,
      metis: matches[1]?.commitment ?? null,
    };
    approvals.push(approval);
    inherited.find((t) => t.asset === asset)?.approvals.push(r.Generation);
  }
  return { inherited, approvals };
}

// Compare receipt positions only within a single authenticated chain.
// A later registration cannot repair an earlier activation on that chain.
export function checkLegacyActivation(approvals, registrations, changes, history) {
  const positions = new Map(
    history.map(({ BlockHash, Receipt, Index }, i) => [[BlockHash, Receipt, Index].join("/"), i]),
  );
  const position = (e) => positions.get([e.blockHash, e.receipt, e.index].join("/"));
  for (const change of changes) {
    const local = registrations.get(change.commitment);
    assert(local, "unknown asset route");
    const token = local.registration.l1Token.toLowerCase();
    for (const approval of approvals) {
      if (approval.token !== token) continue;
      const registration = registrations.get(approval.ethereum);
      assert(
        approval.ethereum &&
          approval.ethereum === approval.metis &&
          registration &&
          position(registration) < position(change),
        "asset route preceded full inherited registration",
      );
    }
  }
}

// Replay each source separately. A later activation must not mask a point
// where the last path was permanently closed. Pauses retain the entitlement.
export function legacyPaths(registrations, changes, read) {
  const states = new Map();
  const paths = new Map();
  for (const [commitment, { kind, registration }] of registrations) {
    if (kind !== legacyKind) continue;
    const asset = registration.l2Asset.toLowerCase();
    const path = { commitment, status: 0, cutoff: 0n };
    if (!paths.has(asset)) paths.set(asset, []);
    paths.get(asset).push(path);
    states.set(commitment, { asset, path });
  }
  for (const { commitment, status, cutoff } of changes) {
    const state = states.get(commitment);
    if (!state) continue;
    const { asset, path } = state;
    const old = BigInt(path.status);
    const next = BigInt(status);
    if (next === sendStatus.closed) {
      assert(old === sendStatus.enabled || old === sendStatus.paused, "invalid historical closure");
      assert(
        paths.get(asset).some((p) => p !== path && BigInt(p.status) === sendStatus.enabled),
        "last historical path closed",
      );
    } else {
      assert(
        cutoff === 0n &&
          ((next === sendStatus.enabled && (old === 0n || old === sendStatus.paused)) ||
            (next === sendStatus.paused && old === sendStatus.enabled)),
        "invalid historical route transition",
      );
    }
    path.status = status;
    path.cutoff = cutoff;
  }
  for (const { path } of states.values())
    assert.equal(
      read(path.commitment),
      (path.cutoff << 8n) | BigInt(path.status),
      "historical route word differs",
    );
  return paths;
}
