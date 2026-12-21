"""Cross-check A/C receipts and emit per-transaction and per-Batch costs."""

import csv
import hashlib
import json
import re
import sys
from pathlib import Path


def settlement(scheme, fork):
    root = Path(scheme, "contracts", fork, "L1Settlement.sol")
    artifact = json.loads((root / "L1Settlement.json").read_text())
    metadata = artifact["metadata"]
    settings = metadata["settings"]
    assert metadata["compiler"]["version"].startswith("0.8.39+")
    assert settings["viaIR"] and settings["evmVersion"] == fork
    assert settings["optimizer"] == {"enabled": True, "runs": 200}

    # Compiler AST identifiers depend on source order. Compare the complete
    # storage graph, including nested struct members, without those identifiers.
    def normalize(value):
        if isinstance(value, dict):
            return {
                normalize(k): normalize(v) for k, v in value.items() if k != "astId"
            }
        if isinstance(value, list):
            return [normalize(v) for v in value]
        if isinstance(value, str):
            return re.sub(r"\)\d+(?=_storage|$)", ")", value)
        return value

    layout = normalize(artifact["storageLayout"])
    assert {x["label"]: x["slot"] for x in layout["storage"]}["publishedBitmap"] == "10"
    runtime = bytes.fromhex(artifact["deployedBytecode"]["object"].removeprefix("0x"))
    print(
        scheme,
        fork,
        metadata["compiler"]["version"],
        "viaIR runs=200",
        len(runtime),
        "runtime bytes, SHA256",
        hashlib.sha256(runtime).hexdigest(),
    )
    abi = artifact["abi"]
    legacy = scheme == "A"

    def take(name):
        (entry,) = (e for e in abi if e.get("name") == name)
        return entry

    full, compact = take("publishDA"), take("publishDACompact")
    for fn, old, new in [(full, "offset", "groupIndex"), (compact, "totalAndOffset", "totalAndGroupIndex")]:
        _, index, proof = fn["inputs"]
        assert index["name"] == (old if legacy else new)
        assert proof["name"] == ("rangeProof" if legacy else "proof")
        index["name"], proof["name"] = new, "proof"

    def param(name, typ, indexed=False):
        return dict(name=name, type=typ, internalType=typ, indexed=indexed)

    manifest = param("manifest", "bytes") if legacy else dict(full["inputs"][0], indexed=False)
    published = [param("offset", "uint32"), param("count", "uint32")] if legacy else [param("groupIndex", "uint32")]
    for name, args in [("BatchRegistered", [manifest]), ("DAPublished", published)]:
        event = take(name)
        assert event == dict(name=name, type="event", anonymous=False,
                             inputs=[param("batchID", "bytes32", True), *args])
        abi.remove(event)
    return artifact["methodIdentifiers"], layout, abi


sizes = [
    1,
    2,
    5,
    6,
    7,
    8,
    11,
    12,
    13,
    18,
    19,
    24,
    25,
    65,
    78,
    79,
    128,
    129,
    133,
    193,
    248,
    249,
    255,
    256,
]
assert len(set(sizes)) == len(sizes) == 24
assert set(Path("batches").glob("*.json")) == {Path(f"batches/{n}.json") for n in sizes}
assert set(Path("batches").glob("*.blobs")) == {
    Path(f"batches/{n}.blobs") for n in sizes
}
for n in sizes:
    assert Path(f"batches/{n}.blobs").stat().st_size == n * 131072
    assert (
        len(json.loads(Path(f"batches/{n}.json").read_text())["BlobVersionedHashes"])
        == n
    )
if sys.argv[1:] == ["--inputs"]:
    sys.exit(0)


def proof_nodes(data):
    fixed = 132 if data[:4].hex() == "cd12ea18" else 356
    nodes = int.from_bytes(data[fixed - 32 : fixed], "big")
    assert len(data) == fixed + nodes * 32
    return nodes


signatures = {
    "A": ("0xfd1c057f9153ed68fab30ea866c76b2fe3cbb3530a232982f8de0410a9c5f845",
          "0x903aabc8d743e961babce11cc62a667d04baa0c6b443455b53efa09b88a70227"),
    "C": ("0x38730cf6c4e8602cd3f6b76b5f4264af8471233dc5fe864821bc615b962d72d8",
          "0x44c207bde63c45d62caa42243d893ad84f973408cf3ebad54bca32556f184cda"),
}


def word(value):
    return value.to_bytes(32, "big")


def events(row, scheme, n):
    registration, publication = signatures[scheme]
    normalized = []
    receipt = row["Receipt"]
    for log in receipt["logs"]:
        topic, batch = log["topics"]
        assert batch == row["BatchID"] and log["address"] == row["Registry"]
        raw = bytes.fromhex(log["data"][2:])
        if topic == registration:
            if scheme == "A":
                assert raw[:64] == word(32) + word(256)
                raw = raw[64:]
            assert len(raw) == 256 and raw == bytes.fromhex(row["Data"][2:])[4:260]
            normalized.append(("register", log["address"], raw[:224]))
        else:
            assert topic == publication
            start, count = row["Offset"], row["Count"]
            if scheme == "A":
                assert raw == word(start) + word(count)
            else:
                g = int.from_bytes(raw, "big")
                assert raw == word(g) and 6 * g == start < n and min(6, n - start) == count
            normalized.append(("publish", log["address"], start, count))
    return normalized


def schedule(scenario, n):
    if scenario == "reorg":
        return [(0, 6), (6, 6), (6, 6)]
    if scenario in ("maxproof", "missing", "frozen"):
        return [(6, 6)]
    if scenario == "sparse":
        return [(12, 6), (0, 6)]
    return [(i, min(6, n - i)) for i in range(0, n, 6)]


with (
    open("transactions.csv", "w", newline="") as txfile,
    open("summary.csv", "w", newline="") as batches,
):
    tx = csv.writer(txfile, lineterminator="\n")
    tx.writerow(
        "fork upgrades scenario n scheme sequence offset count path canonical execution blob bytes zeros nonzeros nodes bitmap hash registrationDataGas publicationDataGas".split()
    )
    summary = csv.writer(batches, lineterminator="\n")
    fields = "txs registration fullContinuation compact total bytes zeros nonzeros nodes blob registrationDataGas publicationDataGas".split()
    summary.writerow(
        [
            "fork",
            "upgrades",
            "scenario",
            "n",
            *[s + "_" + k for s in "AC" for k in fields],
            "A_minus_C",
            "saving_pct",
        ]
    )

    def costs(key, scheme):
        path = Path("receipts", "-".join(map(str, (*key, scheme))) + ".json")
        items = json.loads(path.read_text())
        assert [(row["Offset"], row["Count"]) for row in items] == schedule(
            key[2], key[3]
        )
        ordered = json.loads(Path(f"batches/{key[3]}.json").read_text())["BlobVersionedHashes"]
        values = dict.fromkeys(fields, 0)
        bitmap = 0
        for i, item in enumerate(items):
            if key[2] == "reorg" and i == 2:
                bitmap = 0
            receipt = item["Receipt"]
            data = bytes.fromhex(item["Data"][2:])
            missing = key[2] == "missing"
            compact = missing or (
                i > 0 and key[2] != "reorg" and not (key[2] == "competition" and i == 1)
            )
            assert data[:4].hex() == ("cd12ea18" if compact else "d1951ee2")
            nodes = proof_nodes(data)
            n = key[3]
            index = item["Offset"] if scheme == "A" else item["Offset"] // 6
            if compact:
                assert data[36:100] == word(n << 32 | index) + word(96)
            else:
                assert data[228:260] == bytes.fromhex(item["Root"][2:])
                assert data[260:324] == word(index) + word(320)
            proof = item["Proof"] or []
            assert nodes == len(proof)
            assert data[132 if compact else 356:] == b"".join(bytes.fromhex(h[2:]) for h in proof)
            if scheme == "C":
                assert nodes <= 6
                if key[2] == "maxproof":
                    assert nodes == 6
            expected = [] if missing else (["publish"] if bitmap else ["register", "publish"])
            assert [e[0] for e in events(item, scheme, n)] == expected
            if not missing:
                bitmap |= ((1 << item["Count"]) - 1) << item["Offset"]
            assert int(item["Bitmap"], 16) == bitmap
            assert item["BatchID"] == items[0]["BatchID"]
            assert item["Root"] == items[0]["Root"]
            assert len(item["Hashes"]) == item["Count"]
            assert item["Hashes"] == ordered[item["Offset"]:item["Offset"] + item["Count"]]
            assert item["ZeroBytes"] == data.count(0)
            assert receipt["type"] == "0x3" and int(receipt["status"], 16) == int(
                not missing
            )
            method = (
                "registration"
                if len(receipt["logs"]) == 2
                else ("compact" if data[:4].hex() == "cd12ea18" else "fullContinuation")
            )
            if missing:
                assert (
                    not receipt["logs"]
                    and int(item["Bitmap"], 16) == 0
                    and method == "compact"
                )
                method = "failedCompact"
            gas = int(receipt["gasUsed"], 16)
            blob = int(receipt["blobGasUsed"], 16)
            assert gas <= (300000 if key[0] == "osaka" else 400000)
            assert blob == item["Count"] * 131072
            canonical = key[2] != "reorg" or i == 2
            registration_gas = 8 * (320 if scheme == "A" else 256) if len(expected) == 2 else 0
            publication_gas = 8 * (64 if scheme == "A" else 32) if expected else 0
            tx.writerow(
                [
                    *key,
                    scheme,
                    i,
                    item["Offset"],
                    item["Count"],
                    method,
                    canonical,
                    gas,
                    blob,
                    len(data),
                    data.count(0),
                    len(data) - data.count(0),
                    nodes,
                    item["Bitmap"],
                    receipt["transactionHash"],
                    registration_gas,
                    publication_gas,
                ]
            )
            if canonical and not missing:
                values["txs"] += 1
                values[method] += gas
                values["total"] += gas
                values["bytes"] += len(data)
                values["zeros"] += data.count(0)
                values["nonzeros"] += len(data) - data.count(0)
                values["nodes"] += nodes
                values["blob"] += blob
                values["registrationDataGas"] += registration_gas
                values["publicationDataGas"] += publication_gas
        return items, values

    paired = 0
    for fork in ("osaka", "amsterdam"):
        original, layout, abi = settlement("A", fork)
        current, new_layout, new_abi = settlement("C", fork)
        assert new_layout == layout
        assert current == original and abi == new_abi
        assert current["publishDACompact(bytes32,uint64,bytes32[])"] == "cd12ea18"
        assert "d1951ee2" in current.values()
        for upgrades in (0, 16):
            for n in sizes:
                scenarios = ["normal"]
                if n == 19:
                    scenarios.append("missing")
                    scenarios += ["sparse", "competition"]
                if n == 193:
                    scenarios.append("maxproof")
                if n in (133, 193, 255):
                    scenarios.append("reorg")
                for scenario in scenarios:
                    key = (fork, upgrades, scenario, n)
                    left, a = costs(key, "A")
                    right, c = costs(key, "C")
                    assert len(left) == len(right) and a["blob"] == c["blob"]
                    for x, y in zip(left, right):
                        assert all(
                            x[k] == y[k]
                            for k in [
                                "Offset",
                                "Count",
                                "Hashes",
                                "Bitmap",
                                "Sender",
                                "Registry",
                                "Nonce",
                            ]
                        )
                        old, new = (bytes.fromhex(row["Data"][2:]) for row in (x, y))
                        assert old[:4] == new[:4]
                        if old[:4].hex() == "d1951ee2":
                            assert old[4:228] == new[4:228]
                        else:
                            assert old[4:36] == new[4:36]
                        delta = proof_nodes(old) - proof_nodes(new)
                        assert len(old) - len(new) == 32 * delta
                        assert x["BatchID"] != y["BatchID"] and x["Root"] != y["Root"]
                        assert events(x, "A", n) == events(y, "C", n)
                    if scenario == "missing":
                        continue
                    if scenario == "reorg":
                        for rows in (left, right):
                            assert (
                                rows[1]["Receipt"]["transactionHash"]
                                == rows[2]["Receipt"]["transactionHash"]
                            )
                            assert (
                                len(rows[1]["Receipt"]["logs"]) == 1
                                and len(rows[2]["Receipt"]["logs"]) == 2
                            )
                    if scenario == "normal":
                        assert int(right[-1]["Bitmap"], 16) == (1 << n) - 1

                    assert a["registrationDataGas"] - c["registrationDataGas"] == 512
                    assert a["publicationDataGas"] - c["publicationDataGas"] == 256 * c["txs"]
                    paired += 1
                    diff = a["total"] - c["total"]
                    summary.writerow(
                        [
                            *key,
                            *a.values(),
                            *c.values(),
                            diff,
                            round(100 * diff / a["total"], 4),
                        ]
                    )

    assert paired == 120
    for scheme in "AC":
        for n in (193, 255):
            costs(("amsterdam", 16, "frozen", n), scheme)

# These executions are recovery checks, excluded from the paired cost totals.
for scheme in "AC":
    for n in (193, 255):
        original = json.loads(
            Path(f"receipts/osaka-16-reorg-{n}-{scheme}.json").read_text()
        )[1]
        (retry,) = json.loads(
            Path(f"receipts/amsterdam-16-frozen-{n}-{scheme}.json").read_text()
        )
        before, after = original["Receipt"], retry["Receipt"]
        assert before["transactionHash"] == after["transactionHash"]
        assert before["type"] == after["type"] == "0x3"
        assert before["status"] == after["status"] == "0x1"
        assert [e[0] for e in events(original, scheme, n)] == ["publish"]
        assert [e[0] for e in events(retry, scheme, n)] == ["register", "publish"]
        assert int(retry["Bitmap"], 16) == 63 << 6
        assert int(after["blobGasUsed"], 16) == 6 * 131072
        assert all(
            original[k] == retry[k]
            for k in ["Offset", "Count", "Hashes", "Data", "BatchID", "Registry", "Root", "Proof", "Nonce", "Sender"]
        )
        assert int(after["gasUsed"], 16) <= 300000
        print(
            f"{scheme} Frozen N={n}: {int(before['gasUsed'], 16)} -> {int(after['gasUsed'], 16)}"
        )
