#!/usr/bin/env python3
"""Measure Linux SSH lease commands without syncing the local repository."""

import argparse
import json
import pathlib
import statistics
import subprocess
import tempfile
import time
import uuid


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", default="crabbox")
    parser.add_argument("--lease", required=True)
    parser.add_argument("--samples", type=int, default=10, help="warm samples per command")
    args = parser.parse_args()
    if args.samples < 1:
        parser.error("--samples must be positive")
    remote = "/tmp/crabbox-command-overhead-" + uuid.uuid4().hex
    base = [args.binary]
    identity = ["--id", args.lease]
    uploaded = False
    with tempfile.TemporaryDirectory(prefix="crabbox-command-overhead-") as directory:
        payload = pathlib.Path(directory) / "payload"
        payload.write_bytes(b"x" * 1024)
        commands = {
            "inspect": ["inspect", *identity, "--json"],
            "run": ["run", *identity, "--no-sync", "--", "true"],
            "cp": ["cp", *identity, str(payload), "SANDBOX:" + remote],
        }
        try:
            for name, command in commands.items():
                warm = []
                for sample in range(args.samples + 1):
                    if name == "cp":
                        uploaded = True  # A failed transfer can still create its destination.
                    started = time.monotonic()
                    result = subprocess.run(base + command, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                    elapsed = time.monotonic() - started
                    print(json.dumps({"command": name, "sample": sample, "phase": "first" if sample == 0 else "warm", "seconds": elapsed, "exit": result.returncode}), flush=True)
                    if result.returncode:
                        raise SystemExit(result.returncode)
                    if sample:
                        warm.append(elapsed)
                print(json.dumps({"command": name, "samples": len(warm), "medianSeconds": statistics.median(warm), "minSeconds": min(warm), "maxSeconds": max(warm)}), flush=True)
        finally:
            if uploaded:
                result = subprocess.run(base + ["run", *identity, "--no-sync", "--", "rm", "-f", "--", remote], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                if result.returncode:
                    raise SystemExit("remote payload cleanup failed; remove " + remote + " from the lease")


if __name__ == "__main__":
    main()
