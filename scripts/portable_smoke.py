"""Smoke-test a built FetchLane binary on loopback, optionally under QEMU."""

import argparse
import http.client
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import time


def check_service(cmd, root, env):
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    listen = f"127.0.0.1:{port}"
    settings = {
        "server": {"listen": listen, "origin": f"http://{listen}"},
        "database": {"path": str(root / "test.sqlite")},
        "storage": {},
    }
    for volume in ("ssd", "persistent"):
        folder = root / volume
        folder.mkdir()
        settings["storage"][volume] = {"path": str(folder), "budget_bytes": 1 << 30}
    config = root / "test.json"
    config.write_text(json.dumps(settings), encoding="utf-8")
    options = ["--config", str(config)]
    for step in (["config", "check"], ["migrate", "apply"]):
        subprocess.run(cmd + step + options, env=env, cwd=root, timeout=60,
                       check=True, stdout=subprocess.DEVNULL)
    with subprocess.Popen(cmd + ["serve"] + options, env=env, cwd=root) as proc:
        try:
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                if proc.poll() is not None:
                    raise RuntimeError(f"server exited with status {proc.returncode}")
                conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
                try:
                    conn.request("GET", "/readyz")
                    response = conn.getresponse()
                    if response.status == 200:
                        print("PASS config, migration and readiness", flush=True)
                        return
                except OSError:
                    pass
                finally:
                    conn.close()
                time.sleep(0.2)
            raise TimeoutError("server did not become ready")
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("--emulator", type=Path)
    args = parser.parse_args()
    cmd = [str(args.binary.resolve(strict=True))]
    if args.emulator:
        cmd.insert(0, str(args.emulator.resolve(strict=True)))
    # Never inherit deployment path overrides, especially the database path.
    env = {k: os.environ[k] for k in ("PATH", "SYSTEMROOT", "GOMAXPROCS") if k in os.environ}
    with tempfile.TemporaryDirectory(prefix="fetchlane-smoke-") as tmp:
        check_service(cmd, Path(tmp).resolve(), env)


if __name__ == "__main__":
    main()
