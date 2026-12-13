#!/usr/bin/env python3
"""Exercise a dedicated FetchLane Surge candidate through its public API."""

import argparse
import hashlib
import http.cookiejar
import json
import os
from pathlib import Path
import re
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid


class StopRedirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class AcceptanceError(Exception):
    pass


def require(condition, message):
    if not condition:
        raise AcceptanceError(message)


class Candidate:
    def __init__(self, base, username, password, commit, timeout):
        url = urllib.parse.urlsplit(base)
        require(url.scheme in ("http", "https") and url.hostname and not url.username
                and url.path in ("", "/") and not url.query and not url.fragment,
                "candidate URL must be an HTTP(S) origin")
        require(url.scheme == "https" or url.hostname in ("localhost", "127.0.0.1", "::1"),
                "use HTTPS or a loopback tunnel for candidate login")
        self.base = base.rstrip("/")
        self.timeout = timeout
        self.opener = urllib.request.build_opener(StopRedirects(), urllib.request.ProxyHandler({}),
                                                   urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
        self.csrf = ""
        self.tasks = []
        self.build = self.request("GET", "/api/v1/version")
        require(self.build.get("commit") == commit, "candidate commit differs from --commit")
        self.request("GET", "/readyz")
        session = self.request("POST", "/api/v1/session/local", {"username": username, "password": password})
        self.csrf = session["csrf"]
        self.request("GET", "/api/v1/admin/storage")

    def request(self, method, route, payload=None, key=None, raw=False):
        headers = {"Origin": self.base, "Accept": "application/json"}
        if self.csrf and method != "GET":
            headers["X-CSRF-Token"] = self.csrf
        if key:
            headers["Idempotency-Key"] = key
        data = None
        if payload is not None:
            data = json.dumps(payload).encode()
            headers["Content-Type"] = "application/json"
        request = urllib.request.Request(self.base + route, data, headers, method=method)
        try:
            response = self.opener.open(request, timeout=min(self.timeout, 30))
        except urllib.error.HTTPError as error:
            with error:
                raise AcceptanceError(f"{method} {route.split('?')[0]} returned HTTP {error.code}") from None
        except (urllib.error.URLError, TimeoutError, OSError):
            raise AcceptanceError(f"{method} {route.split('?')[0]} interrupted") from None
        if raw:
            return response
        with response:
            value = response.read()
            return json.loads(value) if value else None

    def wait(self, probe, description, seconds=None):
        deadline = time.monotonic() + (self.timeout if seconds is None else seconds)
        while time.monotonic() < deadline:
            result = probe()
            if result is not None:
                return result
            time.sleep(0.5)
        raise AcceptanceError(f"timed out waiting for {description}")

    def wait_proxy(self, online):
        def current():
            engines = self.request("GET", "/api/v1/downloaders")["items"]
            surge = next((item for item in engines if item["id"] == "surge"), None)
            require(surge is not None, "Surge is missing from the candidate capability registry")
            return True if surge["available"] == online else None
        self.wait(current, "expected Surge readiness")

    def create(self, spec):
        engine = spec.get("engine")
        selection = {"mode": "manual", "downloader_id": engine} if engine else {"mode": "smart"}
        payload = {"source": {"kind": "url", "url": spec["url"]}, "selection": selection}
        if spec.get("native_sha256"):
            payload["options"] = {"expected_sha256": spec["sha256"]}
        key = str(uuid.uuid4())
        item = self.request("POST", "/api/v1/tasks", payload, key)
        self.tasks.append(item["id"])
        repeated = self.request("POST", "/api/v1/tasks", payload, key)
        require(repeated["id"] == item["id"], "idempotent submit returned a different task")
        return item["id"]

    def task(self, task_id):
        return self.request("GET", f"/api/v1/tasks/{task_id}")

    def reserve(self):
        return int(self.request("GET", "/api/v1/quota")["reserved_bytes"])

    def files(self, task_id):
        return self.request("GET", f"/api/v1/files?task_id={task_id}")

    def audit(self, action, task_id):
        query = {"action": action}
        while True:
            page = self.request("GET", "/api/v1/admin/audit?" + urllib.parse.urlencode(query))
            result = [entry for entry in page["items"] if entry["subject_id"] == task_id]
            if result or not page.get("next_cursor"):
                return result
            query["before"] = page["next_cursor"]

    def wait_ready(self, task_id, baseline, minimum=None, race_loser=None):
        observed_peak = baseline

        def ready():
            nonlocal observed_peak
            observed_peak = max(observed_peak, self.reserve())
            task = self.task(task_id)
            if task["status"] in ("failed", "cancelled"):
                code = task.get("error", {}).get("code", "unspecified")
                raise AcceptanceError(f"task {task_id} {task['status']} with code {code}")
            return task if task["status"] == "ready" else None

        task = self.wait(ready, "task to become ready")
        ready_at = time.monotonic()
        if race_loser:
            loser = self.wait(lambda: self.audit("task_race_reclaimed", task_id) or None, "stopped loser cleanup")
            require(len(loser) == 1 and loser[0]["detail"]["backend"] == race_loser
                    and loser[0]["detail"]["phase"] == "stopped", "unexpected loser or cleanup state")
            winner = self.audit("task_race_winner", task_id)
            require(len(winner) == 1 and winner[0]["detail"]["backend"] == task["downloader_id"],
                    "race winner audit does not identify the published engine")
            require(winner[0]["id"] < loser[0]["id"], "losing attempt reclaimed before publication")
            started = self.audit("task_race_started", task_id)
            require(len(started) == 1 and int(started[0]["detail"].get("reserved_bytes", 0)) > 0,
                    "expected exactly one second attempt with a positive storage reservation")
        if minimum is not None:
            require(observed_peak - baseline >= minimum, "did not observe the required simultaneous reservation")
        self.wait(lambda: True if self.reserve() == baseline else None, "owner reservations to return to baseline")
        return task, observed_peak - baseline, ready_at

    def verify_file(self, task_id, spec):
        files = self.files(task_id)
        require(len(files["items"]) == 1 and not files.get("next_cursor"), "expected exactly one published file")
        file = files["items"][0]
        expected_hash, expected_size = spec["sha256"].lower(), spec["bytes"]
        require(file["sha256"] == expected_hash and int(file["bytes"]) == expected_size,
                "published metadata differs from fixture SHA-256 or length")
        digest, length = hashlib.sha256(), 0
        with self.request("GET", f"/api/v1/files/{file['id']}/content", raw=True) as response:
            while chunk := response.read(128 * 1024):
                length += len(chunk)
                require(length <= expected_size, "downloaded file exceeded fixture length")
                digest.update(chunk)
        require(length == expected_size and digest.hexdigest() == expected_hash, "published bytes failed verification")
        return length

    def verify_budget(self, spec):
        baseline = self.reserve()
        blockers = []
        for item in spec["blockers"]:
            previous = self.reserve()
            blockers.append(self.create(item))
            self.wait(lambda: True if self.reserve() > previous else None, "blocker reservation")
        blocked = self.create(spec["blocked"])
        reason = spec["queue_reason"]

        def queued():
            task = self.task(blocked)
            require(task["status"] == "queued", "budget-blocked task started")
            return True if task.get("queue_reason") == reason else None

        self.wait(queued, "expected queue reason")
        for task_id in (blocked, *blockers):
            self.request("POST", f"/api/v1/tasks/{task_id}/cancel")
            self.wait(lambda: True if self.task(task_id)["status"] == "cancelled" else None, "cancelled task")
            require(not self.files(task_id)["items"], "cancelled task published a file")
        self.wait(lambda: True if self.reserve() == baseline else None, "budget to recover after cancellation")
        return {"blocked": blocked, "blockers": blockers, "queue_reason": reason}

    def run(self, spec, phase, previous):
        if spec.get("kind") == "budget":
            return self.verify_budget(spec)
        baseline = self.reserve()
        start = time.monotonic()
        kind = spec.get("kind", "download")
        if kind == "wait_for_proxy":
            require(phase == "offline" and spec.get("engine") == "surge", "queue probe needs offline manual Surge")
            task_id = self.create(spec)

            def waiting():
                task = self.task(task_id)
                require(task["status"] == "queued", "unready manual Surge task started")
                return True if task.get("queue_reason") == "downloader_unavailable" else None

            self.wait(waiting, "manual Surge task to be held while proxy is offline")
            require(self.reserve() == baseline, "offline task reserved capacity")
            return {"task_id": task_id, "status": "queued", "queue_reason": "downloader_unavailable",
                    "baseline_reserved_bytes": baseline}
        if kind == "restore":
            require(phase == "restored" and previous, "restore requires the prior offline report")
            queued = previous[spec["queued_case"]]
            task_id = queued["task_id"]
            require(re.fullmatch(r"[a-f0-9]{32}", task_id), "invalid task ID in offline report")
            self.tasks.append(task_id)
            baseline = queued["baseline_reserved_bytes"]
        else:
            task_id = self.create(spec)
        task, peak, ready_at = self.wait_ready(task_id, baseline, spec.get("min_reserved_bytes"), spec.get("race_loser"))
        require(task.get("downloader_id") == spec["winner"], "published with an unexpected downloader")
        if phase == "offline":
            for event in self.audit("task_race_started", task_id):
                require("surge" not in (event["detail"]["primary"], event["detail"]["alternate"]),
                        "offline fallback dispatched Surge")
        size = self.verify_file(task_id, spec)
        if spec.get("volume"):
            detail = self.request("GET", f"/api/v1/admin/tasks/{task_id}")
            require(detail["staging_volume"] == spec["volume"], "unexpected winner staging volume")
        return {"task_id": task_id, "winner": task["downloader_id"], "bytes": size,
                "peak_reserved_bytes": peak, "ready_after_seconds": round(ready_at - start, 2),
                "verified_after_seconds": round(time.monotonic() - start, 2)}

    def cancel_unfinished(self):
        for task_id in self.tasks:
            try:
                if self.task(task_id)["status"] not in ("ready", "failed", "cancelled"):
                    self.request("POST", f"/api/v1/tasks/{task_id}/cancel")
            except AcceptanceError:
                continue


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--commit", required=True, help="exact build commit from /api/v1/version")
    parser.add_argument("--manifest", required=True, type=Path)
    parser.add_argument("--phase", required=True, choices=("online", "offline", "restored"))
    parser.add_argument("--case", action="append", default=[], help="run only the named case, repeatable")
    parser.add_argument("--previous-report", type=Path, help="successful offline report for a restore case")
    parser.add_argument("--report", required=True, type=Path)
    parser.add_argument("--timeout", type=float, default=180)
    args = parser.parse_args()
    report = {"commit": args.commit, "phase": args.phase, "results": []}
    client = None
    try:
        require(args.timeout >= 1, "timeout must be positive")
        cases = json.loads(args.manifest.read_text(encoding="utf-8"))[args.phase]
        require(isinstance(cases, list) and cases, "manifest phase must contain cases")
        if args.case:
            selected = set(args.case)
            cases = [case for case in cases if case["name"] in selected]
            require({case["name"] for case in cases} == selected, "a selected case is absent from this phase")
        previous = {}
        if args.previous_report:
            earlier = json.loads(args.previous_report.read_text(encoding="utf-8"))
            require(earlier.get("phase") == "offline" and earlier.get("status") == "passed"
                    and earlier.get("commit") == args.commit, "previous report is not a successful matching offline run")
            previous = {item["name"]: item for item in earlier["results"] if item.get("status") == "queued"}
        for case in cases:
            require(re.fullmatch(r"[a-zA-Z0-9_-]{1,64}", case["name"]), "invalid case label")
            if case.get("kind") not in ("budget", "wait_for_proxy"):
                require(re.fullmatch(r"[a-fA-F0-9]{64}", case["sha256"]) and int(case["bytes"]) >= 0,
                        "fixture requires a SHA-256 digest and non-negative length")
        username = os.environ.get("FETCHLANE_ACCEPT_USER")
        password = os.environ.get("FETCHLANE_ACCEPT_PASSWORD")
        require(username and password, "set FETCHLANE_ACCEPT_USER and FETCHLANE_ACCEPT_PASSWORD")
        client = Candidate(args.base_url, username, password, args.commit, args.timeout)
        client.wait_proxy(args.phase != "offline")
        for case in cases:
            result = {"name": case["name"]}
            report["results"].append(result)
            result.update(client.run(case, args.phase, previous))
        report["status"] = "passed"
    except AcceptanceError as error:
        report.update(status="failed", error=str(error))
    except (KeyError, TypeError, ValueError, OSError):
        report.update(status="failed", error="invalid manifest, response or local file")
    finally:
        if client is not None and report.get("status") != "passed":
            report["submitted_task_ids"] = client.tasks
            client.cancel_unfinished()
        args.report.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(f"{args.phase}: {report['status']} ({len(report['results'])} cases)")
    if report["status"] != "passed":
        print(report["error"])
    return report["status"] != "passed"


if __name__ == "__main__":
    raise SystemExit(main())
