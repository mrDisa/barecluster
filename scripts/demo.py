#!/usr/bin/env python3
"""Real-process acceptance scenarios, no containers, no third-party packages."""
import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
TOKEN = "local-demo-only-token-" + os.urandom(16).hex()


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default=str(ROOT / "bin/barecluster"))
    parser.add_argument("--output", default=str(ROOT / "artifacts/demo"))
    args = parser.parse_args()
    binary = str(Path(args.binary).resolve())
    output = Path(args.output)
    output.mkdir(parents=True, exist_ok=True)
    processes, logs, results = [], [], []
    controller_port = free_port()
    base = f"http://127.0.0.1:{controller_port}"
    env = dict(os.environ, CLUSTER_TOKEN=TOKEN)
    work = tempfile.TemporaryDirectory(prefix="barecluster-demo-")
    state = Path(work.name) / "state.json"
    bootstrap = Path(work.name) / "bootstrap.json"
    launch = {"executable": binary, "args": ["workload"]}
    bootstrap.write_text(json.dumps({"demo": {"replicas": 3, "launch": launch}}))

    def start(name, arguments):
        log = (output / (name + ".log")).open("a")
        logs.append(log)
        p = subprocess.Popen([binary] + arguments, env=env, stdout=log, stderr=log)
        processes.append(p)
        return p

    def controller():
        return start("controller", ["controller", "-listen", f"127.0.0.1:{controller_port}",
                                   "-state", str(state), "-bootstrap", str(bootstrap)])

    def agent(name):
        port = free_port()
        return start(name, ["agent", "-id", name, "-listen", f"127.0.0.1:{port}",
                           "-advertise", f"http://127.0.0.1:{port}", "-controller", base,
                           "-allow-executable", binary])

    def api(path="/status", method="GET", data=None, auth=True):
        req = urllib.request.Request(base + path, method=method,
                                     data=None if data is None else json.dumps(data).encode(),
                                     headers={"Content-Type": "application/json"})
        if auth:
            req.add_header("Authorization", "Bearer " + TOKEN)
        with urllib.request.urlopen(req, timeout=8) as response:
            return json.load(response)

    def wait(predicate, label, timeout=25):
        deadline, last = time.monotonic() + timeout, None
        while time.monotonic() < deadline:
            try:
                last = api()
                if predicate(last):
                    return last
            except (OSError, ValueError):
                pass
            time.sleep(0.25)
        raise AssertionError(f"Timeout: {label}; last status: {last}")

    def healthy(n):
        return lambda s: s["services"]["demo"]["healthy"] == n and s["services"]["demo"]["desired"] == n

    def capture(label, status):
        path = output / f"{len(results) + 1:02d}-{label}.json"
        path.write_text(json.dumps(status, indent=2))
        results.append({"scenario": label, "passed": True, "evidence": path.name})
        print("PASS", label, flush=True)

    def replicas(s):
        return [r for n in s["nodes"] if n["online"] for r in n["replicas"]]

    def stop(p, hard=False):
        if p.poll() is None:
            p.send_signal(signal.SIGKILL if hard else signal.SIGTERM)
            p.wait(timeout=12)

    try:
        cp = controller()
        a1, a2 = agent("node1"), agent("node2")
        status = wait(healthy(3), "default replicas")
        capture("default-start", status)
        try:
            api(auth=False)
            raise AssertionError("Unauthenticated status accepted")
        except urllib.error.HTTPError as error:
            assert error.code == 401
        # All replicas are selected through the public controller gateway.
        ids = {api("/proxy/demo/work?ms=1", auth=False)["replica_id"] for _ in range(9)}
        assert len(ids) == 3, ids
        capture("gateway-and-auth", api())
        api("/services/demo/scale", "POST", {"replicas": 5})
        capture("scale-up", wait(healthy(5), "scale to 5"))
        api("/services/demo/scale", "POST", {"replicas": 2})
        capture("scale-down", wait(healthy(2), "scale to 2"))
        victim = replicas(api())[0]
        os.kill(victim["pid"], signal.SIGKILL)
        status = wait(lambda s: healthy(2)(s) and victim["id"] not in {r["id"] for r in replicas(s)}, "workload replacement")
        assert any("disappeared" in event["message"] for event in status["events"])
        capture("workload-crash-recovery", status)
        node1_pids = [r["pid"] for n in status["nodes"] if n["id"] == "node1" for r in n["replicas"]]
        stop(a1, hard=True)
        status = wait(lambda s: healthy(2)(s) and any(n["id"] == "node1" and not n["online"] for n in s["nodes"]), "node failure")
        time.sleep(1.5)
        for pid in node1_pids:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                continue
            raise AssertionError(f"orphan workload still alive: {pid}")
        capture("agent-crash-and-orphan-cleanup", status)
        a3 = agent("node3")
        api("/services/demo/scale", "POST", {"replicas": 4})
        status = wait(lambda s: healthy(4)(s) and all(sum(r["service"] == "demo" for r in n["replicas"]) == 2 for n in s["nodes"] if n["online"]) and sum(n["online"] for n in s["nodes"]) == 2, "new node balanced")
        capture("new-node-and-balancing", status)
        old_ids = {r["id"] for r in replicas(status)}
        stop(cp)
        cp = controller()
        status = wait(lambda s: healthy(4)(s) and {r["id"] for r in replicas(s)} == old_ids, "controller rediscovery")
        capture("controller-restart-persistence", status)
        api("/services/demo", "PUT", {"replicas": 2, "launch": launch,
             "autoscale": {"enabled": True, "min": 2, "max": 4, "target_inflight": 1}})
        wait(healthy(2), "autoscale baseline")
        stop_load = threading.Event()
        failures = []

        def load():
            while not stop_load.is_set():
                try:
                    api("/proxy/demo/work?ms=1000", auth=False)
                except OSError as error:
                    failures.append(str(error))

        with concurrent.futures.ThreadPoolExecutor(max_workers=16) as pool:
            jobs = [pool.submit(load) for _ in range(16)]
            try:
                status = wait(healthy(4), "autoscale up", timeout=25)
                capture("autoscale-up", status)
            finally:
                stop_load.set()
                for job in jobs:
                    job.result(timeout=12)
        if failures:
            raise AssertionError(f"Load requests failed: {failures[:3]}")
        capture("autoscale-down", wait(healthy(2), "autoscale down", timeout=40))
        # Return to two manually managed replicas, then graceful shutdown to zero.
        api("/services/demo", "PUT", {"replicas": 2, "launch": launch})
        api("/services/demo/scale", "POST", {"replicas": 0})
        capture("scale-to-zero", wait(healthy(0), "scale to zero"))
        print(f"All {len(results)} scenarios passed. Evidence: {output}")
    finally:
        for p in reversed(processes):
            stop(p)
        for log in logs:
            log.close()
        (output / "results.json").write_text(json.dumps(results, indent=2))
        work.cleanup()


if __name__ == "__main__":
    main()
