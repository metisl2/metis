import assert from "node:assert/strict";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";

const dir = process.argv[2];
const probe = "github.com/ethereum/go-ethereum/candidateprobe";
const files = new Map();
const replace = (file, pattern, replacement) => {
  const text = files.get(file) ?? readFileSync(file, "utf8");
  const matches = [...text.matchAll(pattern)];
  assert.equal(matches.length, 1, file + " " + pattern);
  files.set(file, text.replace(pattern, replacement));
};
const hit = (event, index = "-1", raw = "nil") =>
  'probe.Hit("' + event + '", ' + index + ", " + raw + ")";
const after = (file, line, insert) =>
  replace(file, new RegExp(RegExp.escape(line), "g"), "$&\n" + insert + "\n");
const before = (file, line, insert) =>
  replace(file, new RegExp(RegExp.escape(line), "g"), insert + "\n$&");
const fn = (file, name, insert) =>
  replace(
    file,
    new RegExp(
      "^func (?:\\([^)]*\\) )?" + RegExp.escape(name) + "(?:\\[.*?\\])?\\([^{}]*\\{",
      "gm",
    ),
    "$&\n" + insert + "\n",
  );
mkdirSync(join(dir, "geth/candidateprobe"), { recursive: true });
for (const suffix of ["", "_test"]) {
  writeFileSync(
    join(dir, `geth/candidateprobe/probe${suffix}.go`),
    readFileSync(join(import.meta.dirname, `candidate-probe${suffix}.go.in`)),
  );
}
replace("internal/testcandidate/sample.go", /\/\/ Begin observation\./g, "probe.Begin(id)");
replace("internal/testcandidate/sample.go", /\/\/ End observation\./g, "probe.End()");
replace(
  join(dir, "geth/core/types/transaction.go"),
  /func \(tx \*Transaction\) UnmarshalBinary\(b \[\]byte\) error \{/g,
  "func (tx *Transaction) UnmarshalBinary(b []byte) (result error) {\n" +
    hit("geth", "-1", "b") +
    "\ndefer func(){if result==nil{" +
    hit("geth-ok", "-1", "b") +
    "}else{" +
    hit("geth-error", "-1", "b") +
    "}}()",
);
after(
  "protocol/production.go",
  "*r = body.signed(wire.Replay.Header, wire.Replay.OriginalInput, wire.Signatures, wire.SignerKeys, wire.KeyRevealWitnesses)",
  hit("record", "int(r.Header.Height)", "r.OriginalInput"),
);
after(
  "protocol/production.go",
  "body, err := wire.Body.decode()",
  hit("replay", "int(wire.Header.Height)", "wire.OriginalInput"),
);
fn(
  "protocol/ssz.go",
  "UnmarshalSSZ",
  `defer func(){
 switch v:=any(value).(type){
 case *CandidateDelivery: ${hit("delivery", "-1", "v.OriginalInput")}
 case *[]KeyRevealCommitment: ${hit("commitments", "-1", "input")}
 case *CandidateInput:
  ${hit("full", "-1", "input")}
  for i,b:=range v.Transactions{${hit("envelope-copy", "i", "b")}}
 }
}()`,
);
fn(
  "protocol/ssz.go",
  "MarshalSSZ",
  `switch any(value).(type) {
 case *CandidateInput: ${hit("encode")}
 case *CandidateDelivery: ${hit("encode-delivery")}
}`,
);
fn("protocol/ssz.go", "matchesSSZ", hit("compare", "-1", "raw"));
fn("protocol/payload.go", "DescribeObject", hit("descriptor", "-1", "original"));
fn("protocol/production.go", "marshal", hit("encode-replay", "-1", "tail"));
replace(
  "protocol/production.go",
  /^func \(r Record\) MarshalSSZ\(\) \(\[\]byte, error\) \{/gm,
  "$&\n" + hit("encode-record", "-1", "r.OriginalInput") + "\n",
);
for (const op of ["err = ", "return "])
  replace(
    "node/replay.go",
    new RegExp(RegExp.escape(op + "retainReceipt(signed.Clone())"), "g"),
    hit("receipt") + "\n$&",
  );
fn("protocol/production.go", "decodeReplayWire", hit("read-replay", "-1", "raw"));
fn("protocol/auth.go", "WithWitnesses", hit("export", "-1", "f.original()"));
fn("protocol/replay.go", "AppendOriginal", hit("original-output", "-1", "f.original()"));
if (existsSync("protocol/signed.go")) {
  fn("protocol/signed.go", "MarshalResult", hit("encode-result", "-1", "s.record.OriginalInput"));
  fn("protocol/signed.go", "Fields", hit("fields"));
  // Instrument the actual payload clone, including callers outside Fields
  // and copies from reusable database reads. Count a key.Clone only once.
  for (const [file, expr, kind, expected] of [
    ["protocol/signed.go", /bytes\.Clone\((sig|[\w.]+Signature)\)/g, "signature", 5],
    ["protocol/signed.go", /bytes\.Clone\((w\.(?:PublicKey|Proof))\)/g, "reveal", 2],
    ["protocol/key.go", /bytes\.Clone\((k\.PublicKey)\)/g, "key", 1],
    ["protocol/auction.go", /bytes\.Clone\(([\w.]+Signature)\)/g, "signature", 6],
    ["protocol/delivery_recovery.go", /bytes\.Clone\(([\w.]+Signature)\)/g, "signature", 1],
    ["consensus/bids.go", /bytes\.Clone\((r\.OpenSignature)\)/g, "signature", 1],
    ["consensus/direct.go", /bytes\.Clone\((r\.OpenSignature)\)/g, "signature", 1],
    ["signer/signer.go", /bytes\.Clone\((s\.publicKey\.PublicKey)\)/g, "key", 1],
    ["node/key_reveals.go", /bytes\.Clone\((v\.(?:PublicKey|Proof))\)/g, "reveal", 2],
    ["storage/replay.go", /(?<=PublicKey: )bytes\.Clone\((key)\)/g, "key", 1],
    ["storage/replay.go", /(?<!PublicKey: )bytes\.Clone\((key|proof)\)/g, "reveal", 2],
  ]) {
    const source = files.get(file) ?? readFileSync(file, "utf8");
    assert.equal([...source.matchAll(expr)].length, expected, file + " " + kind);
    files.set(file, source.replace(expr, `bytes.Clone(probe.Observe("copy-${kind}", $1))`));
  }
  fn("protocol/signed.go", "Record", hit("export", "-1", "s.record.OriginalInput"));
}
if (existsSync("protocol/candidate.go")) {
  fn("protocol/candidate.go", "scanCandidate", hit("scan", "-1", "raw"));
  after(
    "protocol/replay.go",
    "f.public.tail = bytes.Clone(tail)",
    hit("public-prefix", "-1", "f.public.tail"),
  );
}
if (existsSync("protocol/candidate_view.go")) {
  after("protocol/candidate_view.go", "tx := new(types.Transaction)", hit("reader", "i", "v.raw"));
  // Pin the independently supplied replay at the test boundary, before
  // any reader is requested. No raw bytes escape the temporary overlay.
  after(
    "protocol/replay.go",
    "func (f NativeReplay) Public() PublicReplay { return f.public }",
    'func (f NativeReplay) ProbeOwner(){probe.Hit("provided",-1,f.original())}',
  );
  before("protocol/candidate_resource_test.go", "c, err := f.Candidate().View()", "f.ProbeOwner()");
  before("node/candidate_resource_test.go", 'if id == "stored" {', "f.ProbeOwner()");
}
for (const file of [
  "protocol/replay.go",
  "protocol/public_replay.go",
  "protocol/production.go",
  "protocol/auth.go",
  "protocol/candidate_view.go",
  "protocol/signed.go",
]) {
  if (!existsSync(file)) continue;
  const code = files.get(file) ?? readFileSync(file, "utf8");
  const changed = code.replace(
    /bytes\.Clone\((r\.OriginalInput|s\.record\.OriginalInput|b\.raw|p\.tail|original|out\.OriginalInput|raw)\)/g,
    (_, x) => `func()[]byte{${hit("copy", "-1", x)};return bytes.Clone(${x})}()`,
  );
  if (changed !== code) files.set(file, changed);
}
if (existsSync("consensus/draft.go")) {
  after(
    "consensus/draft.go",
    "d.entries[i].raw = bytes.Clone(d.entries[i].raw)",
    hit("draft-copy", "i", "d.entries[i].raw"),
  );
  replace(
    "consensus/draft.go",
    /\treturn d, nil\n}/g,
    "for i:=range d.entries{" + hit("draft-entry", "i", "d.entries[i].raw") + "}\n$&",
  );
  before(
    "consensus/draft.go",
    "tx, err := d.entries[i].decode()",
    hit("draft-request", "i", "d.entries[i].raw"),
  );
  fn("consensus/draft.go", "sender", hit("draft-sender", "i", "d.entries[i].raw"));
}
fn("execution/candidate.go", "open", hit("state"));
after("execution/candidate.go", "for index, tx := range txs {", hit("position", "index"));
fn("execution/candidate.go", "applyTransaction", hit("apply", "index"));
fn("execution/admission_witness.go", "verifyAdmissionWitness", hit("witness-state", "len(prefix)"));
fn("execution/queue_interval.go", "QueueTransition", hit("queue-state"));
fn("execution/origin_interval.go", "OriginTransition", hit("origin-state"));
after(
  "node/interval.go",
  "db, err := n.ExecutionChain().StateAtContext(ctx, parent.Root, parent.Number)",
  hit("interval-parent"),
);
after(
  "node/interval.go",
  "db, err = execution.OpenIntervalState(ctx, parent.Root, db)",
  hit("interval-state"),
);
fn("signer/signer.go", "ReceiptKey", hit("copy-map", "-1", "b.Signature"));
fn("storage/archive.go", "PendingRecord", hit("read-wal"));
// Startup probes the key directly before restorePending. Selection rereads
// the WAL via readOptional. Both physical accesses must remain visible.
after("node/node.go", "pending, err := n.cl.Has([]byte(storage.PendingRecordKey))", hit("wal-has"));
after(
  "node/node.go",
  "data, err := n.cl.Get([]byte(storage.PendingRecordKey))",
  hit("wal-get", "-1", "data"),
);
after(
  "storage/journal.go",
  "ok, err := db.Has(key)",
  `if string(key)==PendingRecordKey{${hit("wal-has")}}
probe.Row("has",key,nil)`,
);
replace(
  "storage/journal.go",
  /return db\.Get\(key\)/g,
  `data,err:=db.Get(key)
if string(key)==PendingRecordKey{${hit("wal-get", "-1", "data")}}
probe.Row("get",key,data)
return data,err`,
);
fn("storage/archive.go", "PrepareRecord", hit("write-wal", "-1", "record"));
fn("storage/archive.go", "PublishRecord", hit("publish", "int(head.H)"));
for (const [method, event] of [
  ["ReadIntentWithID", "intent"],
  ["readRawIntent", "raw-intent"],
  ["HasIntent", "has-intent"],
  ["ReadSignature", "signature"],
  ["HasSignature", "has-signature"],
  ["Reserve", "reserve"],
])
  fn("storage/signing.go", method, `probe.Slot("${event}",s.key,nil)`);
for (const field of ["intent", "signature", "unsigned"]) {
  replace(
    "storage/signing.go",
    new RegExp(RegExp.escape(`return db.Has(s.${field}Key())`), "g"),
    `key:=s.${field}Key()
    found,err:=db.Has(key)
    probe.Row("has",key,nil)
    return found,err`,
  );
}
after(
  "storage/signing.go",
  "exists, err := db.Has(slot.intentKey())",
  'probe.Row("has",slot.intentKey(),nil)',
);
for (const [line, prefix] of [
  ["for it.Next() {\n\t\t\tsuffix := it.Key()[len(prefix.key):]", "prefix.key"],
  ["for it.Next() {\n\t\tif check != nil {", "prefix"],
  ["found := it.Next()", "prefix"],
  ["bad := it.Next()", "p"],
]) {
  replace(
    "storage/signing.go",
    new RegExp(RegExp.escape(line), "g"),
    line.replace("it.Next()", `probe.Next(it,${prefix})`),
  );
}
after(
  "storage/signing.go",
  "type SigningSlot struct{ key []byte }",
  "func (s SigningSlot) ProbeKey() []byte {return s.key}",
);
fn("storage/signing.go", "StoreSignature", 'probe.Slot("store-signature",s.key,sig)');
fn(
  "storage/signing.go",
  "CompleteRemoteSigning",
  'if len(sig)>0 {probe.Slot("store-signature",s.key,sig)}',
);
fn("storage/delivery.go", "PreparedDelivery", hit("read-prepared", "int(height)"));
fn("storage/delivery.go", "StorePreparedDelivery", hit("write-prepared", "int(height)", "input"));
fn("storage/delivery.go", "DeliveryHistory", hit("delivery-history", "int(height)"));
after(
  "storage/delivery.go",
  "obs, err := decodeDelivery(it.Value())",
  hit("history-entry", "int(height)", "obs.Input"),
);
fn("consensus/recovery.go", "verifyDeliveryWitnesses", hit("delivery-witnesses"));
after(
  "consensus/recovery.go",
  "delivery.raw = bytes.Clone(raw)",
  hit("copy-frame", "-1", "delivery.raw"),
);
fn("storage/delivery.go", "readDelivery", hit("read-delivery"));
fn("storage/delivery.go", "StoreReceivedDelivery", hit("write-delivery", "int(height)", "input"));
fn("signer/result.go", "decodeResultMaterials", hit("sealed", "-1", "raw"));
fn("signer/signer.go", "persistResponse", 'probe.Slot("response",slot.ProbeKey(),signed)');
for (const line of ["return ", "signed, err := "])
  replace(
    "signer/signer.go",
    new RegExp(
      RegExp.escape(line + "s.backend.SignDigest(ctx, signing.MLDSA65, common.Hash(digest))"),
      "g",
    ),
    'probe.Slot("backend",slot.ProbeKey(),nil)' + "\n$&",
  );
fn("node/history.go", "markHalted", hit("halt"));
fn("internal/replay/settled/restore.go", "ReadHistory", hit("history", "int(height)"));
replace(
  "internal/replay/batch.go",
  /^(\s*)(\w+, err := disk.ReadFile\(fmt.Sprintf\("%d.witness.rlp", h\)\))$/gm,
  "$1" + hit("witness", "int(h)") + "\n$2",
);
const Replace = {};
for (const [file, source] of files) {
  const dest = join(dir, "file" + Object.keys(Replace).length + ".go");
  let content = source;
  if (source.includes("probe.")) {
    content = source.replace(/^import \(/m, 'import (\nprobe "' + probe + '"');
    assert.notEqual(content, source, file);
  }
  writeFileSync(dest, content);
  Replace[resolve(file)] = dest;
}
writeFileSync(join(dir, "overlay.json"), JSON.stringify({ Replace }));
