#!/usr/bin/env python3
import argparse
import concurrent.futures
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

GATEWAY_URL = os.environ.get("SAMPLE_GATEWAY_URL", "http://127.0.0.1:8090")
SAMPLE_SERVICES = ("sample-api-gateway", "sample-order", "sample-payment", "sample-inventory")


def send_order(timeout: float = 10.0) -> tuple[int, float]:
    req = urllib.request.Request(
        f"{GATEWAY_URL}/api/orders",
        data=b"{}",
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    start = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            resp.read()
            return resp.status, (time.perf_counter() - start) * 1000
    except urllib.error.HTTPError as exc:
        exc.read()
        return exc.code, (time.perf_counter() - start) * 1000
    except (urllib.error.URLError, TimeoutError, OSError):
        return 0, (time.perf_counter() - start) * 1000


def run_traffic(rps: float, duration: int, workers: int) -> None:
    total = max(1, int(rps * duration))
    interval = 1.0 / max(rps, 0.1)
    results = []

    print(f"Sending {total} requests to {GATEWAY_URL}/api/orders (~{rps} rps, {workers} workers)")
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        futures = []
        next_at = time.perf_counter()
        for _ in range(total):
            delay = next_at - time.perf_counter()
            if delay > 0:
                time.sleep(delay)
            next_at += interval
            futures.append(pool.submit(send_order))
        results = [f.result() for f in concurrent.futures.as_completed(futures)]

    ok = sum(1 for status, _ in results if 200 <= status < 400)
    avg_ms = sum(ms for _, ms in results) / len(results) if results else 0.0
    print(f"Done: total={len(results)} ok={ok} errors={len(results) - ok} avg={avg_ms:.1f}ms")


def docker_wget(service: str, url: str, payload: dict | None = None) -> str:
    # Run inside the Compose network since internal services and telemetry stores aren't host-exposed
    cmd = ["docker", "compose", "exec", "-T", service, "wget", "-qO-"]
    if payload is not None:
        cmd += ["--header=Content-Type: application/json", f"--post-data={json.dumps(payload)}"]
    cmd.append(url)
    res = subprocess.run(cmd, capture_output=True, text=True, check=False)
    if res.returncode != 0:
        raise RuntimeError(f"{service} request failed: {res.stderr.strip()}")
    return res.stdout.strip()


def set_fault(service: str, payload: dict) -> None:
    out = docker_wget(service, "http://127.0.0.1:8080/admin/fault", payload)
    print(f"{service} -> {out}")


def verify() -> None:
    prom_q = urllib.parse.quote('http_server_request_duration_seconds_count{rootsight_project_id="demo-project"}')
    prom = json.loads(docker_wget("sample-api-gateway", f"http://prometheus:9090/api/v1/query?query={prom_q}"))
    series = prom.get("data", {}).get("result", [])
    services = sorted({s.get("metric", {}).get("service_name", "") for s in series} - {""})

    loki_q = urllib.parse.quote('{rootsight_project_id="demo-project"}')
    end_ns = int(time.time() * 1e9)
    start_ns = end_ns - 15 * 60 * 10**9
    loki = json.loads(docker_wget("sample-api-gateway", f"http://loki:3100/loki/api/v1/query_range?query={loki_q}&start={start_ns}&end={end_ns}&limit=20"))
    streams = loki.get("data", {}).get("result", [])

    tempo = json.loads(docker_wget("sample-api-gateway", "http://tempo:3200/api/search?limit=10"))
    traces = tempo.get("traces", [])

    print(f"Prometheus: series={len(series)} services={services}")
    print(f"Loki: streams={len(streams)}")
    print(f"Tempo: traces={len(traces)}")
    if not (series and streams and traces):
        sys.exit(1)


def main() -> None:
    parser = argparse.ArgumentParser(description="Rootsight traffic and fault scenarios")
    sub = parser.add_subparsers(dest="cmd", required=True)

    for name, defaults in (
        ("traffic", (3.0, 20, 6)),
        ("traffic-spike", (35.0, 15, 25)),
    ):
        p = sub.add_parser(name)
        p.add_argument("--rps", type=float, default=defaults[0])
        p.add_argument("--duration", type=int, default=defaults[1])
        p.add_argument("--workers", type=int, default=defaults[2])

    p = sub.add_parser("high-latency")
    p.add_argument("--delay-ms", type=int, default=1200)
    p.add_argument("--duration", type=int, default=20)

    p = sub.add_parser("high-error-rate")
    p.add_argument("--error-rate", type=float, default=0.7)
    p.add_argument("--duration", type=int, default=20)

    p = sub.add_parser("db-slowdown")
    p.add_argument("--db-delay-ms", type=int, default=1500)
    p.add_argument("--duration", type=int, default=20)

    p = sub.add_parser("memory-growth")
    p.add_argument("--steps", type=int, default=3)
    p.add_argument("--step-mb", type=int, default=48)
    p.add_argument("--step-seconds", type=int, default=10)

    p = sub.add_parser("service-failure")
    p.add_argument("--service", default="sample-payment")
    p.add_argument("--duration", type=int, default=15)

    sub.add_parser("reset")
    sub.add_parser("verify")

    args = parser.parse_args()
    match args.cmd:
        case "traffic" | "traffic-spike":
            run_traffic(args.rps, args.duration, args.workers)
        case "high-latency":
            set_fault("sample-payment", {"delay_ms": args.delay_ms})
            run_traffic(3.0, args.duration, 6)
        case "high-error-rate":
            set_fault("sample-payment", {"error_rate": args.error_rate})
            run_traffic(3.0, args.duration, 6)
        case "db-slowdown":
            set_fault("sample-payment", {"db_delay_ms": args.db_delay_ms})
            run_traffic(3.0, args.duration, 6)
        case "memory-growth":
            for step in range(1, args.steps + 1):
                set_fault("sample-payment", {"memory_mb": step * args.step_mb})
                run_traffic(2.0, args.step_seconds, 4)
        case "service-failure":
            subprocess.run(["docker", "compose", "stop", args.service], check=True)
            run_traffic(2.0, args.duration, 4)
        case "reset":
            subprocess.run(["docker", "compose", "start", *SAMPLE_SERVICES], check=False)
            for svc in SAMPLE_SERVICES:
                try:
                    set_fault(svc, {"delay_ms": 0, "db_delay_ms": 0, "error_rate": 0.0, "memory_mb": 0})
                except RuntimeError as exc:
                    print(f"warning: {exc}", file=sys.stderr)
        case "verify":
            verify()


if __name__ == "__main__":
    main()
