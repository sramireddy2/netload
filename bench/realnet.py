#!/usr/bin/env python3
"""netload against scp over a real network.

    python3 bench/realnet.py user@server [--size-mb 150] [--pairs 3] [--dir netload-test]

Run it on the sending machine. It needs `ssh server` to work without a prompt
(a key or an agent), netload installed on both machines, and one port from
7420 to 7439 open to the server for TCP and UDP.

What it does, `--pairs` times over, alternating which goes first:

    idle for 15 s     the referee alone: what the path is like with no upload
    netload send      the referee keeps running; the file is then removed
    idle for 15 s
    scp               the same file, the same way

The referee is something netload has no hand in: irtt, if it is installed
here and on the server (the script starts `irtt server` there for the length
of the test and stops it afterwards), otherwise ping, ten a second. Either
way it measures the round trip of small packets between the same two
machines while the upload runs, which is what a call or a shell session
would feel.

For every upload it reports goodput (file bits per second of wall time) and
the delay added over the idle baseline measured just before it. Everything is
written to a new folder under bench/results/, and the figures for PLAN.md
come from there.

On the server it creates one directory (`--dir`, under the home directory),
writes the test file into it, removes the file after each run, and removes
the directory at the end if it is empty. Nothing else is touched.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import shlex
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from datetime import datetime
from pathlib import Path

IDLE_S = 15.0
TARGET_P95_MS = 30.0
TARGET_GOODPUT_OF_SCP = 0.75


def run(cmd: list[str], **kw) -> subprocess.CompletedProcess:
    return subprocess.run(cmd, text=True, capture_output=True, **kw)


def ssh(host: str, command: str, timeout: float = 30) -> subprocess.CompletedProcess:
    return run(["ssh", "-o", "BatchMode=yes", "--", host, command], timeout=timeout)


def ssh_hostname(host: str) -> str:
    """The machine ssh would connect to for this destination."""
    out = run(["ssh", "-G", "--", host]).stdout
    for line in out.splitlines():
        key, _, value = line.partition(" ")
        if key.lower() == "hostname":
            return value.strip()
    return host.rsplit("@", 1)[-1]


class Referee:
    """Round-trip times of small packets to the server, taken in the background."""

    def __init__(self, kind: str, target: str, out_dir: Path):
        self.kind, self.target, self.out_dir = kind, target, out_dir
        self.proc: subprocess.Popen | None = None
        self.path: Path | None = None

    def start(self, label: str, max_s: float) -> None:
        if self.kind == "irtt":
            self.path = self.out_dir / f"{label}.irtt.json"
            cmd = ["irtt", "client", "-i", "20ms", "-d", f"{max_s:.0f}s", "-l", "172", "-Q",
                   "-o", str(self.path), self.target]
        else:
            self.path = self.out_dir / f"{label}.ping.txt"
            cmd = ["ping", "-D", "-n", "-i", "0.1", "-w", f"{max_s:.0f}", self.target]
        out = subprocess.DEVNULL if self.kind == "irtt" else open(self.path, "w")
        self.proc = subprocess.Popen(cmd, stdout=out, stderr=subprocess.DEVNULL)

    def stop(self) -> list[tuple[float, float | None]]:
        """Stops measuring and returns (unix time sent, round trip in ms or None if lost)."""
        assert self.proc and self.path
        self.proc.send_signal(2)  # both tools write their results when interrupted
        try:
            self.proc.wait(timeout=20)
        except subprocess.TimeoutExpired:
            self.proc.kill()
        return parse_irtt(self.path) if self.kind == "irtt" else parse_ping(self.path)


def parse_ping(path: Path) -> list[tuple[float, float | None]]:
    """ping -D prints "[unix time] 64 bytes from ...: icmp_seq=7 ttl=55 time=12.3 ms".
    A sequence number that never appears was lost."""
    seen: dict[int, tuple[float, float]] = {}
    line_re = re.compile(r"^\[(\d+\.\d+)\].*icmp_seq=(\d+).*time=([\d.]+) ms")
    for line in path.read_text().splitlines():
        m = line_re.match(line)
        if m:
            rtt = float(m.group(3))
            # The stamp is when the reply arrived; the probe left one round trip earlier.
            seen[int(m.group(2))] = (float(m.group(1)) - rtt / 1000.0, rtt)
    if not seen:
        return []
    first, last = min(seen), max(seen)
    t0 = seen[first][0]
    rows: list[tuple[float, float | None]] = []
    for seq in range(first, last + 1):
        if seq in seen:
            rows.append(seen[seq])
        else:
            rows.append((t0 + (seq - first) * 0.1, None))
    return rows


def parse_irtt(path: Path) -> list[tuple[float, float | None]]:
    data = json.loads(path.read_text())
    rows: list[tuple[float, float | None]] = []
    for trip in data.get("round_trips", []):
        sent = trip["timestamps"]["client"]["send"]["wall"] / 1e9
        rtt = trip.get("delay", {}).get("rtt")
        rows.append((sent, None if trip.get("lost") not in (None, "false", False) or rtt is None else rtt / 1e6))
    return rows


def percentile(values: list[float], q: float) -> float:
    ordered = sorted(values)
    if not ordered:
        return float("nan")
    at = q / 100.0 * (len(ordered) - 1)
    low = int(at)
    high = min(low + 1, len(ordered) - 1)
    return ordered[low] + (ordered[high] - ordered[low]) * (at - low)


def describe(rows: list[tuple[float, float | None]], start: float, end: float, baseline_ms: float | None) -> dict:
    """What the referee saw between two moments, as delay added over a baseline."""
    inside = [(t, rtt) for t, rtt in rows if start <= t <= end]
    rtts = [rtt for _, rtt in inside if rtt is not None]
    out = {
        "probes": len(inside),
        "lost_pct": 100.0 * (len(inside) - len(rtts)) / len(inside) if inside else float("nan"),
        "rtt_p50_ms": percentile(rtts, 50),
        "rtt_p95_ms": percentile(rtts, 95),
    }
    if baseline_ms is not None:
        added = [rtt - baseline_ms for rtt in rtts]
        out.update({
            "baseline_ms": baseline_ms,
            "added_p50_ms": percentile(added, 50),
            "added_p95_ms": percentile(added, 95),
            "added_p99_ms": percentile(added, 99),
            "added_max_ms": max(added) if added else float("nan"),
        })
    return out


def one_upload(tool: str, label: str, args, referee: Referee, source: Path, remote_file: str, out_dir: Path) -> dict:
    size = source.stat().st_size
    referee.start(label, IDLE_S + args.max_s + 30)
    idle_start = time.time()
    time.sleep(IDLE_S)
    if tool == "netload":
        cmd = [args.netload, "send", "--json", "--progress", "none",
               "--telemetry", str(out_dir / f"{label}.telemetry.jsonl")]
        if args.budget:
            cmd += ["--budget", args.budget]
        if args.cc:
            cmd += ["--cc", args.cc]
        if args.remote_path:
            cmd += ["--remote-path", args.remote_path]
        cmd += [str(source), f"{args.host}:{remote_file}"]
    else:
        cmd = ["scp", "-q", "-o", "BatchMode=yes", str(source), f"{args.host}:{remote_file}"]
    start = time.time()
    proc = run(cmd, timeout=args.max_s)
    end = time.time()
    time.sleep(2)
    rows = referee.stop()

    idle = describe(rows, idle_start + 1, start - 0.5, None)
    # The baseline is the path at its best just before the upload: the low
    # end of the idle round trips, as netload's own baseline is.
    idle_rtts = [rtt for t, rtt in rows if idle_start + 1 <= t <= start - 0.5 and rtt is not None]
    baseline = percentile(idle_rtts, 10) if idle_rtts else None
    result = {
        "label": label, "tool": tool, "ok": proc.returncode == 0,
        "seconds": end - start, "bytes": size,
        "goodput_mbit": size * 8 / (end - start) / 1e6,
        "idle": {**idle, "jitter_p95_minus_p10_ms": (percentile(idle_rtts, 95) - percentile(idle_rtts, 10)) if idle_rtts else None},
        "during": describe(rows, start + 0.5, end, baseline),
        "start_unix": start, "end_unix": end,
    }
    if not result["ok"]:
        result["error"] = (proc.stderr or proc.stdout).strip()[-2000:]
    elif tool == "netload":
        try:
            own = json.loads(proc.stdout)
            result["netload"] = {key: own.get(key) for key in ("seconds", "rate_bps", "connections", "congestion", "mss")}
            result["netload"]["control"] = own.get("control")
            result["netload"]["delay"] = own.get("delay")
            # netload's own figure leaves out the login; note both.
            result["goodput_after_login_mbit"] = (own.get("rate_bps") or 0) / 1e6
        except json.JSONDecodeError:
            pass
    # The server's copy must be the file that was sent.
    check = ssh(args.host, f"sha256sum -- {shlex.quote(remote_file)} && rm -f -- {shlex.quote(remote_file)}", timeout=300)
    result["intact"] = check.returncode == 0 and check.stdout.split()[:1] == [args.sha256]
    (out_dir / f"{label}.rtt.csv").write_text(
        "unix_s,rtt_ms\n" + "".join(f"{t:.4f},{'' if rtt is None else f'{rtt:.3f}'}\n" for t, rtt in rows))
    return result


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("host", help="the server, as you would give it to ssh")
    ap.add_argument("--size-mb", type=float, default=150.0, help="size of the test file (default 150)")
    ap.add_argument("--pairs", type=int, default=3, help="how many netload/scp pairs (default 3)")
    ap.add_argument("--dir", default="netload-test", help="directory on the server, under the home directory")
    ap.add_argument("--netload", default=os.environ.get("NETLOAD_BIN", "netload"), help="the netload program here")
    ap.add_argument("--remote-path", default="", help="where netload is on the server")
    ap.add_argument("--budget", default="", help="netload's --budget (default: its own, 15ms)")
    ap.add_argument("--cc", default="", help="netload's --cc")
    ap.add_argument("--referee", choices=("auto", "irtt", "ping"), default="auto")
    ap.add_argument("--max-s", type=float, default=600.0, help="give an upload up at most this long")
    ap.add_argument("--out", default="", help="results folder (default: bench/results/<time>-realnet)")
    args = ap.parse_args()

    out_dir = Path(args.out) if args.out else Path(__file__).parent / "results" / f"{datetime.now():%Y%m%d-%H%M%S}-realnet"
    out_dir.mkdir(parents=True, exist_ok=True)

    # Is everything there before anything is sent?
    hello = ssh(args.host, "echo ok")
    if hello.returncode != 0:
        print(f"ssh {args.host} does not work without a prompt:\n{hello.stderr}", file=sys.stderr)
        return 1
    remote_netload = shlex.quote(args.remote_path) if args.remote_path else "netload"
    version = ssh(args.host, f"{remote_netload} version")
    if version.returncode != 0:
        print(f"netload does not run on {args.host}: {version.stderr.strip()}\n"
              "Copy the file `make static` builds to the server first.", file=sys.stderr)
        return 1
    local_version = run([args.netload, "version"]).stdout.strip()
    target = ssh_hostname(args.host)

    kind = args.referee
    irtt_server: subprocess.Popen | None = None
    if kind in ("auto", "irtt"):
        both = shutil.which("irtt") and ssh(args.host, "command -v irtt").returncode == 0
        if both:
            irtt_server = subprocess.Popen(["ssh", "-o", "BatchMode=yes", "--", args.host, "irtt server"],
                                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            time.sleep(2)
            probe = run(["irtt", "client", "-Q", "-d", "1s", "-i", "200ms", target], timeout=20)
            if probe.returncode == 0:
                kind = "irtt"
            else:
                irtt_server.terminate()
                irtt_server = None
        if kind != "irtt":
            if args.referee == "irtt":
                print("irtt is not usable (it must be installed on both machines, with UDP 2112 open)", file=sys.stderr)
                return 1
            kind = "ping"
    referee = Referee(kind, target, out_dir)

    made = ssh(args.host, f"mkdir -p -- {shlex.quote(args.dir)}")
    if made.returncode != 0:
        print(f"cannot make {args.dir} on the server: {made.stderr}", file=sys.stderr)
        return 1

    scratch = Path("/dev/shm") if Path("/dev/shm").is_dir() else Path(tempfile.gettempdir())
    source = scratch / f"netload-realnet-{os.getpid()}.bin"
    size = int(args.size_mb * 1e6)
    with open(source, "wb") as f:
        left = size
        while left > 0:
            chunk = os.urandom(min(left, 1 << 20))
            f.write(chunk)
            left -= len(chunk)
    args.sha256 = run(["sha256sum", str(source)]).stdout.split()[0]
    remote_file = f"{args.dir}/realnet-test.bin"

    meta = {"host_given": args.host, "target": target, "referee": kind, "size_bytes": size,
            "pairs": args.pairs, "netload_here": local_version, "netload_there": version.stdout.strip(),
            "budget": args.budget or "default", "cc": args.cc or "system", "started": datetime.now().isoformat()}
    runs: list[dict] = []
    try:
        for pair in range(1, args.pairs + 1):
            order = ("netload", "scp") if pair % 2 else ("scp", "netload")
            for tool in order:
                label = f"{pair}-{tool}"
                print(f"[{label}] uploading {args.size_mb:g} MB ...", flush=True)
                result = one_upload(tool, label, args, referee, source, remote_file, out_dir)
                runs.append(result)
                d = result["during"]
                print(f"[{label}] {'ok' if result['ok'] and result['intact'] else 'FAILED'}: "
                      f"{result['goodput_mbit']:.1f} Mbit/s, added delay p50 {d.get('added_p50_ms', float('nan')):.1f} ms, "
                      f"p95 {d.get('added_p95_ms', float('nan')):.1f} ms, probes lost {d['lost_pct']:.1f}%", flush=True)
                (out_dir / "results.json").write_text(json.dumps({"meta": meta, "runs": runs}, indent=1))
    finally:
        source.unlink(missing_ok=True)
        ssh(args.host, f"rm -f -- {shlex.quote(remote_file)} {shlex.quote(remote_file + '.netload-partial')}; "
                       f"rmdir -- {shlex.quote(args.dir)} 2>/dev/null")
        if irtt_server:
            irtt_server.terminate()
            ssh(args.host, "pkill -u \"$(id -u)\" -x irtt")

    good = [r for r in runs if r["ok"] and r["intact"]]
    by_tool = {tool: [r for r in good if r["tool"] == tool] for tool in ("netload", "scp")}
    lines = [f"# netload against scp over a real network ({meta['started'][:16]})", "",
             f"Server `{target}`, referee {kind}, {args.size_mb:g} MB file, {args.pairs} pairs. "
             f"netload here: {local_version}; there: {meta['netload_there']}.", "",
             "| Run | Tool | Goodput | Idle round trip (p50) | Idle spread (p95 − p10) | Added delay p50 | p95 | p99 | Probes lost | Intact |",
             "|---|---|---|---|---|---|---|---|---|---|"]
    for r in runs:
        d, idle = r["during"], r["idle"]
        spread = idle.get("jitter_p95_minus_p10_ms")
        lines.append(f"| {r['label']} | {r['tool']} | {r['goodput_mbit']:.1f} Mbit/s | {idle['rtt_p50_ms']:.1f} ms | "
                     f"{'n/a' if spread is None else f'{spread:.1f} ms'} | {d.get('added_p50_ms', float('nan')):.1f} ms | "
                     f"{d.get('added_p95_ms', float('nan')):.1f} ms | {d.get('added_p99_ms', float('nan')):.1f} ms | "
                     f"{d['lost_pct']:.1f}% | {'yes' if r['intact'] else 'NO'} |")
    verdict: dict = {}
    if by_tool["netload"] and by_tool["scp"]:
        nl_good = statistics.median(r["goodput_mbit"] for r in by_tool["netload"])
        scp_good = statistics.median(r["goodput_mbit"] for r in by_tool["scp"])
        nl_p95 = statistics.median(r["during"]["added_p95_ms"] for r in by_tool["netload"])
        scp_p95 = statistics.median(r["during"]["added_p95_ms"] for r in by_tool["scp"])
        verdict = {"netload_goodput_mbit": nl_good, "scp_goodput_mbit": scp_good,
                   "goodput_of_scp": nl_good / scp_good, "netload_added_p95_ms": nl_p95, "scp_added_p95_ms": scp_p95,
                   "met_delay": nl_p95 <= TARGET_P95_MS, "met_goodput": nl_good / scp_good >= TARGET_GOODPUT_OF_SCP}
        lines += ["", f"Medians: netload {nl_good:.1f} Mbit/s for {nl_p95:.1f} ms of added delay (p95); "
                      f"scp {scp_good:.1f} Mbit/s for {scp_p95:.1f} ms.",
                  f"Targets: p95 added delay at most {TARGET_P95_MS:g} ms: {'met' if verdict['met_delay'] else 'MISSED'}; "
                  f"at least {TARGET_GOODPUT_OF_SCP:.0%} of scp's goodput: "
                  f"{'met' if verdict['met_goodput'] else 'MISSED'} ({nl_good / scp_good:.0%})."]
    (out_dir / "summary.md").write_text("\n".join(lines) + "\n")
    (out_dir / "results.json").write_text(json.dumps({"meta": meta, "runs": runs, "verdict": verdict}, indent=1))
    print("\n".join(lines[4:]))
    print(f"\nresults: {out_dir}")
    return 0 if len(good) == len(runs) else 1


if __name__ == "__main__":
    sys.exit(main())
