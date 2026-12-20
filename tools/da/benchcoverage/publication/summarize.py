"""Cross-check A/C receipts and emit per-transaction and per-Batch costs."""

import csv
import json
import re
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
    return artifact["methodIdentifiers"], layout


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
    78,
    79,
    133,
    193,
    248,
    249,
    255,
    256,
]
with (
    open("transactions.csv", "w", newline="") as txfile,
    open("summary.csv", "w", newline="") as batches,
):
    tx = csv.writer(txfile, lineterminator="\n")
    tx.writerow(
        "fork upgrades scenario n scheme sequence offset count path canonical execution blob bytes zeros bitmap hash".split()
    )
    summary = csv.writer(batches, lineterminator="\n")
    fields = "txs registration fullContinuation compact total bytes zeros blob".split()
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
        values = dict.fromkeys(fields, 0)
        for i, item in enumerate(items):
            receipt = item["Receipt"]
            data = bytes.fromhex(item["Data"][2:])
            missing = key[2] == "missing"
            assert data[:4].hex() in ("d1951ee2", "cd12ea18")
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
                values["blob"] += blob
        return items, values

    for fork in ("osaka", "amsterdam"):
        original, layout = settlement("A", fork)
        current, new_layout = settlement("C", fork)
        assert new_layout == layout
        assert current == {
            **original,
            "publishDACompact(bytes32,uint64,bytes32[])": "cd12ea18",
        }
        for upgrades in (0, 16):
            for n in sizes:
                scenarios = ["normal"]
                if n == 19:
                    costs((fork, upgrades, "missing", n), "C")
                    scenarios += ["limit2", "sparse", "competition"]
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
                            for k in ["Offset", "Count", "Hashes", "Bitmap"]
                        )
                        assert (
                            x["Receipt"]["logs"][-1]["address"]
                            == y["Receipt"]["logs"][-1]["address"]
                        )
                        full, candidate = x["Data"], y["Data"]
                        if candidate.startswith("0xcd12ea18"):
                            assert full[10 + 640 :] == candidate[10 + 192 :]
                            assert int(candidate[74:138], 16) == n << 32 | x["Offset"]
                        else:
                            assert full == candidate
                            assert (
                                x["Receipt"]["transactionHash"]
                                == y["Receipt"]["transactionHash"]
                            )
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
                        assert a["bytes"] - c["bytes"] == 224 * (c["txs"] - 1)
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
for n in (193, 255):
    original = json.loads(Path(f"receipts/osaka-16-reorg-{n}-C.json").read_text())[1]
    (retry,) = json.loads(Path(f"receipts/amsterdam-16-frozen-{n}-C.json").read_text())
    before, after = original["Receipt"], retry["Receipt"]
    assert before["transactionHash"] == after["transactionHash"]
    assert before["type"] == after["type"] == "0x3"
    assert before["status"] == after["status"] == "0x1"
    assert len(before["logs"]) == 1 and len(after["logs"]) == 2
    assert all(original[k] == retry[k] for k in ["Offset", "Count", "Hashes", "Data", "BatchID"])
    print(f"Frozen N={n}: {int(before['gasUsed'], 16)} -> {int(after['gasUsed'], 16)}")
