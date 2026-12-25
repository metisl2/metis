import assert from "node:assert/strict";
import { test } from "node:test";
import { keccak256, toHex, concatHex, zeroAddress, zeroHash } from "viem";
import {
  aggregate,
  classify,
  epochRoot,
  checkLegacyInventory,
  checkLegacyActivation,
  legacyPaths,
} from "./solvency.mjs";
import { appliedOrigin, ethereumOpenings } from "./accounting-history.mjs";

test("Ethereum-only registration opens the underlying account before Metis has a supply", async () => {
  const token = "0x322813Fd9A801c5507c9de605d63CEA4f2CE6c44";
  const codeHash = "0x842e40c5f09aec7e7a203a12dbdb6249cfdea76619e8dcaca2c2eef1cd26b04f";
  const active = toHex(8, { size: 20 });
  const blockHash = toHex(41, { size: 32 });
  const balance = toHex(9, { size: 32 });
  const registrations = [token, active, zeroAddress].map((l1Token) => ({
    registration: { l1Token },
  }));
  const requests = new Map();
  const client = {
    async request({ method, params: [address, keys, block] }) {
      assert.equal(method, "eth_getProof");
      assert.deepEqual(block, { blockHash, requireCanonical: true });
      requests.set(address, keys);
      return { address, codeHash };
    },
  };
  const slots = new Map([[active, new Set([balance])]]);
  const proofs = await ethereumOpenings(client, blockHash, slots, registrations);
  assert.deepEqual(requests.get(token.toLowerCase()), []);
  assert.equal(proofs[token.toLowerCase()].codeHash, codeHash);
  assert.deepEqual(requests.get(active), [balance]);
  assert(!requests.has(zeroAddress));
});

test("actual-length epoch root promotes a final odd leaf", () => {
  const [a, b, c] = [1, 2, 3].map((n) => toHex(n, { size: 32 }));
  assert.equal(epochRoot([]), zeroHash);
  assert.equal(epochRoot([a]), a);
  assert.equal(epochRoot([a, b, c]), keccak256(concatHex([keccak256(concatHex([a, b])), c])));
});

test("source debit and target result classify each unit exactly once", () => {
  const check = (result, debit = 1n, nonce = 41n, route = 0x2a02n, count = 42n) =>
    classify({ result, debit, nonce, route, count });
  assert.equal(check(0n), "in-flight");
  assert.equal(check(4n), "disabled");
  assert.equal(check(4n, 1n, 41n, 3n), "disabled");
  assert.equal(check(1n, 1n, 41n, 1n), "delivered");
  for (const route of [0n, 4n, 0x101n, 0x103n, 0x2902n, 0x2b02n])
    assert.throws(() => check(1n, 1n, 41n, route), /source route/);
  assert.equal(check(1n), "delivered");
  for (const result of [2n, 0x2a03n]) {
    assert.equal(check(result), "unpaid-refund");
    assert.equal(check(result, 2n), "paid");
  }
  for (const result of [0n, 1n, 4n]) assert.throws(() => check(result, 2n), /without cancellation/);
  for (const debit of [0n, 3n, 257n]) assert.throws(() => check(1n, debit), /source debit/);
  for (const result of [5n, 256n, 257n, 258n, 260n]) assert.throws(() => check(result), /result/);
  for (const [result, nonce, route] of [
    [3n, 0n, 2n],
    [0x2a03n, 42n, 0x2a02n],
    [0x2a03n, 41n, 0x2b02n],
    [(1n << 72n) | 3n, 41n, (1n << 72n) | 2n],
  ])
    assert.throws(() => check(result, 1n, nonce, route), /cutoff/);
  const max = (1n << 64n) - 1n;
  assert.equal(check((max << 8n) | 3n, 2n, max - 1n, (max << 8n) | 2n, max), "paid");
});

test("both directions conserve principal across delivery, cancellation and refund", () => {
  const verify = (direction, actual, supply, status, pending) => {
    const token = "token",
      asset = "representation";
    const [row] = aggregate({
      representations: [{ token, asset, supply }],
      backing: [{ token, actual, locked: actual }],
      messages: [{ token, amount: 10n, status, direction }],
    });
    assert.deepEqual(
      [row.B, row.R, row.P_EM, row.P_ME, row.margin],
      [actual, supply, direction === 0 ? pending : 0n, direction === 1 ? pending : 0n, 0n],
    );
  };
  for (const status of ["in-flight", "disabled", "unpaid-refund"]) {
    verify(1, 100n, 90n, status, 10n);
    verify(0, 110n, 100n, status, 10n);
  }
  verify(1, 90n, 90n, "delivered", 0n);
  verify(0, 110n, 110n, "delivered", 0n);
  for (const d of [0, 1]) verify(d, 100n, 100n, "paid", 0n);
});

test("unapproved liabilities, deduplication and deficits stay local to their underlying", () => {
  const first = { asset: "approved", token: "A", supply: 80n };
  const cut = {
    representations: [
      first,
      { ...first },
      { token: "A", asset: "unapproved", supply: 20n },
      { token: "B", asset: "B1", supply: 10n },
    ],
    backing: [
      { token: "A", actual: 120n, locked: 99n },
      { token: "B", actual: 200n, excluded: 50n },
    ],
    messages: [],
  };
  const [a, b] = aggregate(cut);
  assert.equal(a.R, 100n);
  assert.equal(a.B, 99n);
  assert.equal(a.margin, -1n);
  assert.equal(a.solvent, false);
  assert.equal(b.margin, 140n);
  assert.throws(
    () =>
      aggregate({ ...cut, representations: [...cut.representations, { ...first, token: "B" }] }),
    /conflicting/,
  );
  assert.throws(() => aggregate({ ...cut, backing: cut.backing.slice(1) }), /opening/);
  assert.throws(
    () => aggregate({ ...cut, representations: [{ ...first, supply: undefined }] }),
    /supply/,
  );
});

test("select Applied from the retained sequence, including ring wrap", () => {
  const network = toHex(11n, { size: 32 });
  const state = new Map([
    [0n, 17n],
    [1n, 11n],
    [6n, (123n << 64n) | 41n],
    [7n, 7n],
  ]);
  const read = (k) => toHex(state.get(BigInt(k)), { size: 32 });
  assert.deepEqual(appliedOrigin(read, network), { number: "41", hash: toHex(7n, { size: 32 }) });
  assert.throws(() => appliedOrigin(read, zeroHash), /network/);
});

test("a partial admission cannot move a shared underlying", () => {
  const approval = {
    Registration: {
      L1Token: "A",
      L2Asset: "T",
      Generation: 1,
      Decimals: 6,
      Directions: 3,
      L1CodeHash: "h1",
      L2CodeHash: "h2",
    },
    Funding: { TotalLiability: 100, AttributableBacking: 105 },
  };
  const migration = {
    PreservedTokens: ["T", "U"].map((L2Asset) => ({ L1Token: "A", L2Asset })),
    AssetApprovals: [approval],
  };
  const inventory = {
    Tokens: [
      { L1Token: "A", L2Asset: "T", Supply: 30 },
      { L1Token: "A", L2Asset: "U", Supply: 70 },
    ],
  };
  const assets = [
    { token: "a", B: 105n, R: 100n, representations: [{ asset: "t" }, { asset: "u" }] },
  ];
  const registration = {
    l1Token: "A",
    l2Asset: "T",
    generation: 1,
    decimals: 6,
    directions: 3,
    l1CodeHash: "h1",
    l2CodeHash: "h2",
  };
  const approved = new Map([["C", { commitment: "C", kind: 4, registration }]]);
  const routes = [approved, new Map()];
  const check = (msgs = []) =>
    checkLegacyInventory(migration, inventory, routes, assets, msgs, ["C"]);
  assert.deepEqual(
    check().inherited.map((t) => t.approvals),
    [[1], []],
  );
  const bad = (kind, changes) =>
    new Map([["X", { kind, registration: { ...registration, ...changes } }]]);
  routes[1] = bad(3, { l2Asset: "other" });
  assert.throws(() => check(), /substitutes/);
  routes[1] = bad(4, { directions: 2 });
  assert.throws(() => check(), /lacks a direction/);
  routes[1] = bad(4, { l2Asset: "other" });
  assert.throws(() => check(), /substitutes/);
  routes[1] = new Map();
  inventory.Tokens[1].L1Token = "B";
  assert.throws(() => check(), /pair differs/);
  inventory.Tokens[1].L1Token = "A";
  const moved = [{ token: "a" }];
  assert.throws(() => check(moved), /before all inherited registrations/);
  routes[1] = approved;
  assert.equal(check(moved).approvals[0].metis, "C");
  const standard = bad(3, { l1Token: "unrelated", l2Asset: "other" });
  const mixed = new Map([...approved, ...standard]);
  assert.equal(
    checkLegacyInventory(migration, inventory, [mixed, mixed], assets, moved, ["C"]).approvals
      .length,
    1,
  );
  // A reservation records a liability. A later generation for the same token
  // or its pending sibling still needs its own authenticated approval.
  for (const l2Asset of ["T", "U"]) {
    const extra = {
      commitment: "D",
      kind: 4,
      registration: { ...registration, l2Asset, generation: 2 },
    };
    const upgraded = new Map([...approved, ["D", extra]]);
    for (const sides of [
      [approved, upgraded],
      [upgraded, approved],
      [upgraded, upgraded],
    ]) {
      assert.throws(
        () => checkLegacyInventory(migration, inventory, sides, assets, moved, ["C"]),
        /frozen approval domain/,
      );
    }
  }
  const pending = { PreservedTokens: migration.PreservedTokens };
  assert.throws(
    () => checkLegacyInventory(pending, inventory, routes, assets, [], []),
    /frozen approval domain/,
  );
  const altered = new Map([
    ["C", { commitment: "C", kind: 4, registration: { ...registration, generation: 2 } }],
  ]);
  assert.throws(
    () => checkLegacyInventory(migration, inventory, [altered, approved], assets, [], ["C"]),
    /differs from inherited approval/,
  );
  // Identical seven fields on both chains cannot substitute for the frozen
  // approval if the controller, domain or funding produced a different C.
  const stale = new Map([["D", { commitment: "D", kind: 4, registration }]]);
  assert.throws(
    () => checkLegacyInventory(migration, inventory, [stale, stale], assets, moved, ["C"]),
    /frozen approval domain/,
  );
  assets[0].B = 99n;
  assert.equal(check().approvals[0].approvedBacking, 105n);
  assets[0].B = 104n;
  assert.throws(() => check(), /custody below/);
  assets[0].B = 105n;
  assets[0].R = 101n;
  assert.throws(() => check(), /supply exceeds/);
  inventory.Tokens.pop();
  assert.throws(() => check(), /incomplete inherited/);
});

test("each historical token retains its own source path at every closure", () => {
  const routes = new Map(
    ["A1", "A2", "B1"].map((c) => [c, { kind: 4, registration: { l2Asset: c[0] } }]),
  );
  const event = (commitment, status, cutoff = 0n) => ({ commitment, status, cutoff });
  const changes = [event("A1", 1), event("B1", 1)];
  const words = { A1: 0x902n, A2: 1n, B1: 1n };
  const read = (c) => words[c];
  const close = event("A1", 2, 9n);
  assert.throws(
    () => legacyPaths(routes, [...changes, close, event("A2", 1)], read),
    /last historical/,
  );
  changes.push(event("A2", 1), event("A2", 3));
  assert.throws(() => legacyPaths(routes, [...changes, close], read), /last historical/);
  changes.push(event("A2", 1), close);
  const paths = legacyPaths(routes, changes, read);
  assert.deepEqual(paths.get("a"), [close, event("A2", 1)]);
  assert.deepEqual(paths.get("b"), [event("B1", 1)]);
  assert.throws(() => legacyPaths(routes, [...changes, event("A1", 1)], read), /transition/);
  words.A1 = 0x802n;
  assert.throws(() => legacyPaths(routes, changes, read), /route word/);
});

test("the same-block registration order must precede activation of a shared underlying", () => {
  const approval = { token: "a", ethereum: "C", metis: "C" };
  const history = [0, 1, 2, 3].map((Index) => ({ BlockHash: "F", Receipt: 1, Index }));
  const receiving = { commitment: "B", blockHash: "F", receipt: 1, index: 2 };
  const initial = { blockHash: "F", receipt: 1, index: 0, registration: { l1Token: "A" } };
  const routes = new Map([
    ["B", initial],
    ["C", { ...initial, index: 3 }],
  ]);
  const check = () => checkLegacyActivation([approval], routes, [receiving], history);
  assert.throws(check, /preceded full/);
  routes.set("C", { ...initial, index: 1 });
  check();
  approval.metis = null;
  assert.throws(check, /preceded full/);
  approval.token = "unrelated";
  check();
});
