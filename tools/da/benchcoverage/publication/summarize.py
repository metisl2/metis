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
    for entry in artifact["abi"]:
        if entry.get("name") == "publishDACompact":
            param = entry["inputs"][1]
            assert param["name"] == ("blobRange" if scheme == "A" else "totalAndOffset")
            param["name"] = "totalAndOffset"
    return artifact["methodIdentifiers"], layout, artifact["abi"]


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


def events(row):
    # BatchID and the last Manifest word depend on the tree. The driver
    # checks those against the local Manifest before writing each receipt.
    logs = row["Receipt"]["logs"]
    return [
        (
            log["address"],
            log["topics"][0],
            log["data"] if i == len(logs) - 1 else log["data"][:-64],
        )
        for i, log in enumerate(logs)
    ]


def schedule(scenario, n):
    if scenario == "reorg":
        part = (63, 2) if n == 255 else (61, 6)
        return [(0, 6), part, part]
    if scenario == "maxproof":
        return [(127, 2)]
    if scenario == "missing":
        return [(6, 6)]
    if scenario == "sparse":
        return [(12, 2), (3, 1)]
    limit = 2 if scenario == "limit2" else 6
    return [(i, min(limit, n - i)) for i in range(0, n, limit)]


with (
    open("transactions.csv", "w", newline="") as txfile,
    open("summary.csv", "w", newline="") as batches,
):
    tx = csv.writer(txfile, lineterminator="\n")
    tx.writerow(
        "fork upgrades scenario n scheme sequence offset count path canonical execution blob bytes zeros nonzeros nodes bitmap hash".split()
    )
    summary = csv.writer(batches, lineterminator="\n")
    fields = "txs registration fullContinuation compact total bytes zeros nonzeros nodes blob".split()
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
        values = dict.fromkeys(fields, 0)
        for i, item in enumerate(items):
            receipt = item["Receipt"]
            data = bytes.fromhex(item["Data"][2:])
            missing = key[2] == "missing"
            compact = missing or (
                i > 0 and key[2] != "reorg" and not (key[2] == "competition" and i == 1)
            )
            assert data[:4].hex() == ("cd12ea18" if compact else "d1951ee2")
            nodes = proof_nodes(data)
            if compact:
                assert (
                    int.from_bytes(data[36:68], "big") == key[3] << 32 | item["Offset"]
                )
            if scheme == "C":
                assert nodes <= 14
                if key[2] == "maxproof":
                    assert nodes == 14
            assert all(log["topics"][1] == item["BatchID"] for log in receipt["logs"])
            assert item["BatchID"] == items[0]["BatchID"]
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
        return items, values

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
                    scenarios += ["limit2", "sparse", "competition"]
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
                                "Nonce",
                            ]
                        )
                        old, new = (bytes.fromhex(row["Data"][2:]) for row in (x, y))
                        assert old[:4] == new[:4]
                        if old[:4].hex() == "d1951ee2":
                            assert old[4:228] == new[4:228]
                        else:
                            assert old[4:100] == new[4:100]
                        delta = proof_nodes(old) - proof_nodes(new)
                        assert delta >= 0 and len(old) - len(new) == 32 * delta
                        if n & (n - 1) == 0:
                            assert old == new and x["BatchID"] == y["BatchID"]
                        else:
                            assert x["BatchID"] != y["BatchID"]

                        assert events(x) == events(y)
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
        assert len(before["logs"]) == 1 and len(after["logs"]) == 2
        assert all(
            original[k] == retry[k]
            for k in ["Offset", "Count", "Hashes", "Data", "BatchID"]
        )
        assert int(after["gasUsed"], 16) <= 300000
        print(
            f"{scheme} Frozen N={n}: {int(before['gasUsed'], 16)} -> {int(after['gasUsed'], 16)}"
        )
