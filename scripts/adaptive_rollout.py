"""Run prebuilt Linux tests in fresh processes. No access to deployed services."""
import argparse
import functools
import json
import os
from pathlib import Path
import statistics
import subprocess
import tempfile

MODES = ("base", "disk", "resource", "both")


@functools.lru_cache(maxsize=1)
def scope_options():
    help_text = subprocess.check_output(["systemd-run", "--help"], text=True)
    return ["--expand-environment=no"] if "--expand-environment=" in help_text else []


def order(modes, rounds):
    for i in range(rounds):
        # Rotate the starting policy and alternate directions between blocks.
        for j in range(len(modes)):
            yield i + 1, modes[(i + (j if i % 2 == 0 else -j)) % len(modes)]


def execute(args, target, mode, folder):
    disk = args.kind == "disk"
    env = dict(os.environ, FETCHLANE_ROLLOUT_DIR=folder,
               FETCHLANE_ROLLOUT_SECONDS=str(args.seconds),
               FETCHLANE_ROLLOUT_IDLE_ONLY=str(int(args.idle_only)),
               FETCHLANE_ROLLOUT_BATCHES=str(args.batches),
               FETCHLANE_ROLLOUT_ARM=mode,
               FETCHLANE_ADAPTIVE_RESOURCES="0" if mode in ("base", "disk") else "1",
               FETCHLANE_BAIDU_IDLE_WRITES="auto" if mode in ("disk", "both") else "0")
    env.pop("FETCHLANE_BAIDU_SMALL_RCVBUF", None)
    if mode == "resource-system":
        env["FETCHLANE_BAIDU_SMALL_RCVBUF"] = "0"
    name = "TestRolloutDisk" if disk else "TestRolloutNetwork"
    cmd = [str(args.binary.resolve()), "-test.run", "^" + name + "$", "-test.timeout", "30m"]
    if args.delay_ms:
        # Never apply a qdisc to an existing network namespace.
        cmd = ["unshare", "-Urn", "sh", "-ec",
               'ip link set lo up; tc qdisc add dev lo root netem delay "$1" limit 20000; shift; exec "$@"',
               "rollout", str(args.delay_ms) + "ms", *cmd]
    if args.cpu or args.memory:
        props = []
        if args.cpu:
            props += ["-p", f"CPUQuota={args.cpu * 100}%"]
        if args.memory:
            props += ["-p", f"MemoryMax={args.memory}M"]
        cmd = ["systemd-run", "--user", "--scope", "-q", *scope_options(), *props, *cmd]
    with target.open("x") as log:
        result = subprocess.run(cmd, env=env, stdout=log, stderr=subprocess.STDOUT)
    lines = target.read_text(errors="replace").splitlines()
    rows = [json.loads(line[8:]) for line in lines if line.startswith("ROLLOUT ")]
    summaries = {r["summary"]: r for r in rows if "summary" in r}
    required = ({"idle"} if args.idle_only else {"idle", "read", "mixed", "recover"}) if disk else {"network"}
    if result.returncode or set(summaries) != required or "PASS" not in lines:
        return {"failure": f"exit={result.returncode} see {target.name}", "tail": lines[-6:]}
    if "recover" in summaries:
        samples = [r for r in rows if r.get("phase") == "recover" and r["interval_s"] >= 0.95]
        summaries["recover"]["recovery_s"] = next(
            (r["elapsed_s"] for r in samples if r["MBps"] >= 0.9 * summaries["idle"]["MBps"]), None)
    return summaries


def summarize(runs, modes):
    output = {}
    for mode in modes:
        results = [r["result"] for r in runs if r["mode"] == mode]
        good = [r for r in results if "failure" not in r]
        group = {"failures": [r["failure"] for r in results if "failure" in r]}
        for phase in good[0] if good else []:
            records = [r[phase] for r in good]
            speeds = [r["MBps"] for r in records]
            item = {"median_MBps": statistics.median(speeds), "worst_MBps": min(speeds),
                    "mean_peak_MiB": statistics.mean(r["rss_kib"] for r in records) / 1024}
            if phase in ("read", "mixed"):
                item["min_reads_s"] = min(r["reads_s"] for r in records)
                item["worst_p95_ms"] = max(r["p95_ms"] for r in records)
            if phase == "recover":
                item["recovery_s"] = [r["recovery_s"] for r in records]
            group[phase] = item
        output[mode] = group
    return output


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("kind", choices=["disk", "network"])
    p.add_argument("binary", type=Path)
    p.add_argument("output", type=Path, help="new report directory")
    p.add_argument("--volume", type=Path)
    p.add_argument("--rounds", type=int, default=3)
    p.add_argument("--seconds", type=int, default=35, help="minimum seconds per disk phase")
    p.add_argument("--cpu", type=int, default=0)
    p.add_argument("--memory", type=int, default=0, help="MiB, systemd user scope")
    p.add_argument("--delay-ms", type=int, default=0, help="one-way loopback delay, isolated network only")
    p.add_argument("--idle-only", action="store_true")
    p.add_argument("--isolate", action="store_true", help="disk diagnostics: slots, pool, extra slot")
    p.add_argument("--batches", type=int, default=0, help="fixed 512 MiB batches per disk phase instead of seconds")
    args = p.parse_args()
    if args.rounds < 1 or args.seconds < 1 or min(args.cpu, args.memory, args.delay_ms, args.batches) < 0:
        p.error("invalid duration, round count or resource setting")
    if args.kind == "disk" and (not args.volume or args.delay_ms):
        p.error("disk requires --volume and no delay")
    if args.kind == "network" and (args.idle_only or args.isolate or args.batches):
        p.error("disk-only options")
    modes = MODES if args.kind == "disk" else ("base", "resource", "resource-system")
    if args.isolate:
        modes = ("base", "slots", "pool", "resource", "plus")
    args.output.mkdir(parents=True, exist_ok=False)
    runs = []
    for number, mode in order(modes, args.rounds):
        target = args.output / f"{number}-{mode}.log"
        with tempfile.TemporaryDirectory(dir=args.volume) as folder:
            result = execute(args, target, mode, folder)
        runs.append({"round": number, "mode": mode, "result": result})
        report = {"options": vars(args), "runs": runs, "groups": summarize(runs, modes)}
        (args.output / "report.json").write_text(json.dumps(report, indent=2, default=str))
        print(number, mode, result.get("failure") or {k: round(v["MBps"], 2) for k,v in result.items()}, flush=True)
        if "failure" in result:
            raise SystemExit(1)


if __name__ == "__main__":
    main()
