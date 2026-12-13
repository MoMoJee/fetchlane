#!/usr/bin/env python3
"""Prepare or verify an isolated FetchLane Xunlei/Surge acceptance run."""

import argparse
import asyncio
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import sqlite3
import sys
from urllib.parse import urlsplit


ENGINES = {"surge", "xunlei"}
ATTEMPT = re.compile(r"[0-9a-f]{32}")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def read_json(path):
    return json.loads(path.read_text(encoding="utf-8"))


def write_json(path, content):
    with path.open("x", encoding="utf-8", newline="\n") as file:
        json.dump(content, file, indent=2)
        file.write("\n")


def prepare(args):
    root = args.output.resolve()
    require(root.is_dir() and not any(root.iterdir()), "output must be a new empty directory")
    require(root.stat().st_uid == os.getuid() and root.stat().st_mode & 0o077 == 0,
            "output must be owned by the operator and private (0700)")
    url = urlsplit(args.url)
    require(url.scheme == "https" and url.hostname and url.username is None and url.port in (None, 443)
            and not url.query and not url.fragment and "?" not in args.url and "#" not in args.url
            and "," not in args.url and "." in url.hostname,
            "fixture must be an unsigned, public HTTPS URL")
    digest = args.sha256.lower()
    require(re.fullmatch(r"[a-f0-9]{64}", digest) and 1 <= args.bytes <= 16 * 1024 * 1024,
            "specify a SHA-256 and a fixture of at most 16 MiB")
    settings = read_json(args.config)
    server = settings["server"]
    host, port = server["listen"].rsplit(":", 1)
    require(host == "127.0.0.1" and 1024 <= int(port) <= 65535
            and server["origin"] == f"http://127.0.0.1:{port}", "candidate must use one unprivileged loopback origin")
    backends = settings["downloaders"]
    require(all(backends.get(key, {}).get("enabled") for key in ENGINES), "enable Surge and Xunlei in the candidate config")
    panel = urlsplit(backends["xunlei"]["panel_base"])
    require(panel.scheme in ("http", "https") and panel.hostname and panel.username is None
            and panel.path.strip("/") and not panel.query and not panel.fragment,
            "Xunlei panel_base must include the deployed CGI base path")
    require(not any(entry.get("enabled") for key, entry in backends.items() if key not in ENGINES),
            "isolate the two competing backends in this config")
    storage = settings["storage"]
    require(not storage.get("raid_staging"), "run this controlled race on one staging volume")
    require(all(not backends[key].get("raid_staging") for key in ENGINES), "remove candidate RAID mappings for this run")
    ssd = Path(storage["ssd"]["path"]).resolve(strict=True)
    persistent = Path(storage["persistent"]["path"]).resolve(strict=True)
    require(ssd.is_dir() and persistent.is_dir() and not any(persistent.iterdir())
            and ssd != persistent and ssd not in persistent.parents and persistent not in ssd.parents,
            "candidate SSD and empty persistent directory must be separate")
    mappings = []
    for backend in sorted(ENGINES):
        entry = backends[backend]
        local = Path(entry["local_root"]).resolve(strict=True)
        remote = PurePosixPath(entry["remote_root"])
        require(ssd in local.parents and local.is_dir() and not any(local.iterdir())
                and remote.is_absolute() and len(remote.parts) > 1 and ".." not in remote.parts,
                f"{backend} must have a dedicated empty staging directory and absolute backend mapping")
        mappings.append(local)
    first, second = mappings
    require(first != second and first not in second.parents and second not in first.parents,
            "backend staging directories overlap")
    loser = (ENGINES - {args.winner}).pop()
    first = args.first or loser
    # A fresh DB and this exact host hint give the named engine the first attempt.
    rule = root / "first-route.txt"
    rule.write_text(f"full:{url.hostname}\n", encoding="utf-8", newline="\n")
    surge = backends["surge"]
    surge.update(replay_hosts=[url.hostname], proxy_networks=[], direct_networks=[], gfw_rules_file="",
                 proxy_rules_file=str(rule) if first == "surge" else "",
                 direct_rules_file=str(rule) if first == "xunlei" else "")
    settings["database"] = {"path": str(root / "candidate.sqlite")}
    settings["scheduler"] = {"max_running_tasks": 2, "default_user_max_running_tasks": 2}
    write_json(root / "fetchlane.json", settings)
    write_json(root / "manifest.json", {"online": [{"name": f"{args.winner}-wins", "url": args.url,
        "bytes": args.bytes, "sha256": digest, "winner": args.winner, "first": first, "race_loser": loser,
        "min_reserved_bytes": args.bytes * 2, "volume": "ssd"}]})
    print(f"Prepared {args.winner}-wins with {first} dispatched first.")


def verify(args):
    root = args.output.resolve(strict=True)
    settings = read_json(root / "fetchlane.json")
    expected, = read_json(root / "manifest.json")["online"]
    report = read_json(args.report)
    require(report.get("status") == "passed" and report.get("phase") == "online"
            and report.get("commit") == args.commit and len(report["results"]) == 1, "report does not match this build and run")
    outcome, = report["results"]
    require(outcome.get("name") == expected["name"], "report case differs from manifest")
    task_id = outcome["task_id"]
    require(ATTEMPT.fullmatch(task_id), "invalid report task ID")
    db = root / "candidate.sqlite"
    require(Path(settings["database"]["path"]) == db and db.resolve(strict=True) == db,
            "candidate database must be inside this run directory")
    with sqlite3.connect(db.as_uri() + "?mode=ro", uri=True) as conn:
        conn.row_factory = sqlite3.Row
        conn.execute("BEGIN")
        task = conn.execute("SELECT * FROM tasks WHERE id=?", (task_id,)).fetchone()
        race = conn.execute("SELECT * FROM task_races WHERE task_id=?", (task_id,)).fetchone()
        require(task and race, "candidate DB has no matching two-attempt race")
        require(task["state"] == "ready" and task["backend"] == expected["winner"]
                and race["backend"] == expected["race_loser"] and race["phase"] == "stopped",
                "unexpected winner or loser terminal state")
        require(task["job_id"] and race["job_id"] and task["attempt_id"] != race["attempt_id"],
                "candidate has no two distinct attempts with recorded native jobs")
        lease_count, = conn.execute("""SELECT (SELECT count(*) FROM tasks WHERE reserved_bytes>0)
            +(SELECT count(*) FROM task_races WHERE reserved_bytes>0)
            +(SELECT count(*) FROM archives WHERE reserved_bytes>0)""").fetchone()
        require(lease_count == 0, "isolated candidate still has active storage reservations")
        rows = conn.execute("SELECT action,detail_json FROM audit_events WHERE subject_id=? AND action IN "
                            "('task_race_started','task_race_winner','task_race_reclaimed') ORDER BY id", (task_id,)).fetchall()
        require([row["action"] for row in rows] == ["task_race_started", "task_race_winner", "task_race_reclaimed"],
                "expected one race, one publication, and post-publication reclaim")
        started, published, reclaimed = [json.loads(row["detail_json"]) for row in rows]
        first = expected.get("first", expected["race_loser"])
        require(started["primary"] == first and {started["primary"], started["alternate"]} == ENGINES
                and int(started["reserved_bytes"]) >= expected["bytes"] and published["attempt_id"] == task["attempt_id"]
                and reclaimed["backend"] == race["backend"], "audit identity or budget differs from candidate rows")
        files = conn.execute("SELECT relative_path,bytes,sha256 FROM files WHERE task_id=?", (task_id,)).fetchall()
        require(len(files) == 1 and files[0]["bytes"] == expected["bytes"] and files[0]["sha256"] == expected["sha256"],
                "candidate DB does not contain the expected single verified artifact")
        require(PurePosixPath(files[0]["relative_path"]).parts[0] == task["attempt_id"],
                "published file is outside the winning attempt")
        require(not args.require_cancel_ack or race["cancel_ack"], "loser never acknowledged a cancel; confirm native termination evidence")
        receipts = {}
        for lane in (task, race):
            attempt = lane["attempt_id"]
            require(ATTEMPT.fullmatch(attempt) and lane["staging_volume"] == "ssd", "invalid attempt or staging volume")
            backend = settings["downloaders"][lane["backend"]]
            local = Path(backend["local_root"]).resolve(strict=True)
            remote = backend["remote_root"]
            fingerprint = hashlib.sha256(f"ssd\0{local}\0{remote}".encode()).hexdigest()
            require(fingerprint == lane["staging_map"], "candidate staging mapping differs from the recorded mapping")
            directory = local / attempt
            if lane is race:
                require(not directory.exists() and not directory.is_symlink(), "losing attempt directory was not reclaimed")
            receipts[lane["backend"]] = {"attempt_id": attempt, "job_id": lane["job_id"],
                "backend_attempt": str(PurePosixPath(remote) / attempt), "local_attempt": str(directory),
                "reserved_bytes": lane["reserved_bytes"]}
        evidence = {"task_id": task_id, "first": started["primary"], "winner": task["backend"], "loser": race["backend"],
                    "loser_cancel_ack": bool(race["cancel_ack"]), "loser_received_bytes": race["received_bytes"],
                    "peak_reserved_bytes": outcome["peak_reserved_bytes"], "bytes": files[0]["bytes"], "attempts": receipts}
    write_json(args.evidence, evidence)
    print(f"Verified publication, exact attempt cleanup, and zero outstanding reservations for {expected['name']}.")


async def relay(args):
    require(1024 <= args.listen_port <= 65535 and 1024 <= args.upstream_port <= 65535
            and args.listen_port != args.upstream_port and 4096 <= args.bytes_per_second <= 1024 * 1024,
            "relay requires distinct loopback ports and an explicit test rate of 4 KiB/s–1 MiB/s")
    loop = asyncio.get_running_loop()
    next_send = loop.time()

    async def copy(source, target, limited):
        nonlocal next_send
        while chunk := await source.read(4096 if limited else 65536):
            if limited:
                now = loop.time()
                next_send = max(next_send, now) + len(chunk) / args.bytes_per_second
                await asyncio.sleep(max(0, next_send - now))
            target.write(chunk)
            await target.drain()

    async def handle(reader, writer):
        upstream = None
        pumps = set()
        try:
            incoming, upstream = await asyncio.wait_for(asyncio.open_connection("127.0.0.1", args.upstream_port), 4)
            pumps = {asyncio.create_task(copy(reader, upstream, False)), asyncio.create_task(copy(incoming, writer, True))}
            await asyncio.wait(pumps, return_when=asyncio.FIRST_COMPLETED)
        except (OSError, TimeoutError):
            pass
        finally:
            for pump in pumps:
                pump.cancel()
            await asyncio.gather(*pumps, return_exceptions=True)
            writer.close()
            if upstream:
                upstream.close()

    server = await asyncio.start_server(handle, "127.0.0.1", args.listen_port)
    async with server:
        await server.serve_forever()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    prep = commands.add_parser("prepare", help="write a fresh candidate config and one-case manifest")
    prep.add_argument("--config", required=True, type=Path)
    prep.add_argument("--output", required=True, type=Path)
    prep.add_argument("--winner", required=True, choices=sorted(ENGINES))
    prep.add_argument("--first", choices=sorted(ENGINES), help="expected first dispatch (default: expected loser)")
    prep.add_argument("--url", required=True)
    prep.add_argument("--bytes", required=True, type=int)
    prep.add_argument("--sha256", required=True)
    check = commands.add_parser("verify", help="inspect only the isolated candidate database and mappings")
    check.add_argument("--output", required=True, type=Path)
    check.add_argument("--report", required=True, type=Path)
    check.add_argument("--commit", required=True)
    check.add_argument("--evidence", required=True, type=Path)
    check.add_argument("--require-cancel-ack", action="store_true")
    throttle = commands.add_parser("relay", help="rate-limit a loopback connection to the existing guarded proxy")
    throttle.add_argument("--listen-port", required=True, type=int)
    throttle.add_argument("--upstream-port", required=True, type=int)
    throttle.add_argument("--bytes-per-second", required=True, type=int)
    args = parser.parse_args()
    os.umask(0o077)
    try:
        if args.command == "prepare":
            prepare(args)
        elif args.command == "verify":
            verify(args)
        else:
            asyncio.run(relay(args))
    except (ValueError, KeyError, IndexError, OSError, sqlite3.Error) as error:
        print(f"Acceptance blocked: {error}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        return 130
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
