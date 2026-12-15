"""Compare outputs before reporting median release timings in nanoseconds."""
import json
import statistics
import subprocess
import sys


def build(*targets, features=""):
    cmd = ["cargo", "test", "--release", "-p", "metis-execution-stf", "--no-run",
           "--message-format=json-render-diagnostics", *targets]
    if features:
        cmd.extend(["--features", features])
    output = subprocess.check_output(cmd, text=True)
    return {item["target"]["name"]: item["executable"]
            for item in map(json.loads, output.splitlines()) if item.get("executable")}


def run(binary, name):
    result = subprocess.run([binary, name, "--exact", "--nocapture"], text=True,
                            stdout=subprocess.PIPE)
    if result.returncode:
        print(result.stdout)
        result.check_returncode()
    if "1 passed" not in result.stdout:
        raise RuntimeError(f"test did not run: {name}")
    return result.stdout.splitlines()


def compare(name, baseline, candidate):
    left = statistics.median(baseline)
    right = statistics.median(candidate)
    print(f"{name} {left} -> {right} ns, time saved {1-right/left:+.2%}")


def replay(binary):
    lines = run(binary, "bench_signed_range")
    expected = "CHECK 48 218 191 143 1612 0xfbeca8ad4180237e2b72fa528e7630aa271c31294bdbbff4bd0899ec3741826b"
    if expected not in lines:
        raise RuntimeError("signed history set or replay digest changed")
    return lines


def sparse():
    binaries = build("--lib", "--test", "normal")
    partial = run(binaries["metis_execution_stf"], "tests::partial_witness_replaces_leaves_before_pruning")
    if sum(line.startswith("ROOT ") for line in partial) != 2:
        raise RuntimeError("incomplete partial-witness comparison")
    times = []
    for _ in range(3):
        lines = replay(binaries["normal"])
        roots = [line.split() for line in lines if line.startswith("ROOT ")]
        missing = []
        for line in lines:
            if line.startswith("STEP "):
                step = line
            elif line.startswith("NEED_PROOF "):
                missing.append((step, line))
        if not times:
            print(*missing, sep="\n")
        if len(roots) != 188 or [step for step, _ in missing] != [
            "STEP TestBatchedSequencerGrowth.json.gz 5",
            "STEP TestBatchedSequencerGrowth.json.gz 7",
            "STEP TestBatchedSequencerGrowth.json.gz 11",
            "STEP TestMaximumKeyRevealExpiryWork.json.gz 4",
        ]:
            raise RuntimeError(f"coverage changed: {len(roots)} matched, {len(missing)} need proof")
        times.append([sum(int(r[i]) for r in roots) for i in (1, 2)])
    compare("188 matched roots, eth_trie -> Reth", *zip(*times))


def crypto(extended):
    features = ("evm2/gmp,evm2/bn254-mcl,evm2/c-kzg,evm2/p256-aws-lc-rs" if extended else
                "evm2/asm-keccak,evm2/secp256k1,evm2/blst,alloy-consensus/secp256k1")
    targets = ["--test", "crypto"]
    if not extended:
        targets.extend(["--test", "normal"])
    binaries = [build(*targets, features=f) for f in ("", features)]
    expected = {"sender", "ecrecover", "keccak4096", "mapG1", "bn254", "modexp", "kzg", "p256"}
    samples = []
    for case in binaries:
        lines = run(case["crypto"], "backends")
        rows = [line.split() for line in lines if line.startswith("MICRO ")]
        results = {name: (int(ns), digest) for _, name, ns, digest in rows}
        if len(rows) != len(expected) or results.keys() != expected:
            raise RuntimeError(f"unexpected microbenchmark set: {rows}")
        samples.append(results)
    for name, (ns, digest) in samples[0].items():
        other, output = samples[1][name]
        if output != digest:
            raise RuntimeError(f"output mismatch: {name}")
        compare(name, [ns], [other])
    if extended:
        return
    times = [[], []]
    for i in (0, 1, 1, 0, 0, 1):
        lines = replay(binaries[i]["normal"])
        times[i].append(int(next(s.split()[2] for s in lines if s.startswith("BENCH all "))))
    print("RangeReplay samples", times)
    compare("RangeReplay", *times)


if sys.argv[1] == "sparse":
    sparse()
else:
    crypto(sys.argv[1] == "extended")
