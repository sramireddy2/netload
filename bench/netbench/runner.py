"""Run one scenario: idle, then load, then idle, probing latency throughout.

Three things are recorded, each independent of the others:

* irtt.json    - round-trip time of a small UDP probe flow (the "other traffic")
* iperf3.json  - what the load generator reports about its own transfer
  (netload.json when netload itself is the load generator)
* queue.csv    - the bottleneck queue's backlog and byte counters, sampled directly

When netload is the load generator it also writes telemetry.jsonl: its own
measurements and delay estimates, which tracking.py compares with irtt.json.
"""

from __future__ import annotations

import csv
import hashlib
import json
import os
import shutil
import subprocess
import tempfile
import threading
import time
from dataclasses import asdict, dataclass, field, replace
from pathlib import Path

from . import topology as t
from .topology import Link

IRTT_PORT = 2112
IPERF_PORT = 5201
NETLOAD_PORT = 7420
NETLOAD_TOKEN = "bench-only-token"  # the bench network is private to this machine
PROBE_PAYLOAD_BYTES = 172  # about one voice-call packet
QUEUE_SAMPLE_INTERVAL_S = 0.1


@dataclass(frozen=True)
class Scenario:
    name: str
    description: str
    link: Link = field(default_factory=Link)
    # Load generator: "iperf3" (the baselines) or "netload" (the tool itself).
    tool: str = "iperf3"
    # netload only: how it holds its rate (user, kernel or both).
    pacing: str | None = None
    # netload only: the congestion control it asks the kernel for (--cc);
    # None leaves the system's (CUBIC).
    cc: str | None = None
    congestion_control: str = "cubic"
    # Fixed application rate cap as a fraction of the link's payload capacity,
    # or None for an unthrottled upload.
    cap_fraction: float | None = None
    # Size of each write the load generator makes. A capped sender that writes
    # big blocks sends them as bursts; one packet's worth per write is smooth.
    # None keeps the tool's default (128 KB).
    write_bytes: int | None = None
    idle_before_s: float = 10.0
    load_s: float = 60.0
    idle_after_s: float = 10.0
    probe_interval_ms: int = 20
    # A second, unthrottled upload (iperf3) that runs for `cross_s` seconds
    # starting `cross_start_s` seconds into the load: a queue someone else builds.
    cross_start_s: float | None = None
    cross_s: float = 0.0
    # What the run is for. Judging netload's delay estimate against the probe:
    # "tracking" (a queue forms and the estimate must follow it) or "control"
    # (no queue, the estimate must stay near zero). Judging its rate control:
    # "adapt" (must meet the goodput and delay targets) or "adapt-info"
    # (reported, not a pass mark).
    measure: str | None = None
    # netload only: let it choose its own rate. Otherwise it is run with
    # --fixed, holding cap_fraction of the link (or sending without limit).
    adaptive: bool = False
    # Adaptive runs: the file's size, as a fraction of what the link could
    # carry in `load_s` seconds. The transfer then takes about `load_s`
    # seconds if netload reaches the goodput it is aiming for.
    size_fraction: float = 0.85
    # netload only, adaptive: its --crowded policy ("yield" or "hold"); None
    # leaves the default.
    crowded: str | None = None
    # The link slows to `slow_fraction` of its rate for `slow_s` seconds,
    # starting `slow_start_s` seconds into the load, then returns.
    slow_start_s: float | None = None
    slow_s: float = 0.0
    slow_fraction: float = 0.5
    # The path gets `longer_by_ms` longer `longer_at_s` seconds into the load
    # and stays that way: a route change.
    longer_at_s: float | None = None
    longer_by_ms: float = 0.0
    # An interruption `interrupt_at_s` seconds into the load (resume.py judges
    # these runs): "outage" (the path silently drops everything, both ways,
    # for `interrupt_s` seconds), "kill-sender" (the sending command is
    # killed, and run again `interrupt_s` seconds later) or "kill-receiver"
    # (the receiver is killed, and started again `interrupt_s` seconds later).
    interrupt: str | None = None
    interrupt_at_s: float = 20.0
    interrupt_s: float = 10.0
    # Adaptive runs: which targets count for this scenario, out of "goodput",
    # "p95", "recovery" and "share" (see control.py). Empty: reported only.
    gates: tuple[str, ...] = ()
    # The "goodput" and "p95" targets, where a scenario's differ from the
    # usual ones (control.py, MARK_GOODPUT_PCT and MARK_P95_MS).
    goodput_limit_pct: float | None = None
    p95_limit_ms: float | None = None
    # "recovery" target: seconds allowed, after the disturbance ends, until
    # netload is sending at 80% of the link again.
    recovery_limit_s: float | None = None
    # netload only, adaptive: its --budget in ms; None leaves the default.
    budget_ms: float | None = None
    # The competing upload: iperf3 with this congestion control, or a second
    # adaptive netload transfer ("netload") sized to last about `cross_s`
    # seconds at half the link.
    cross_congestion_control: str = "cubic"
    cross_tool: str = "iperf3"
    # Head-to-head comparison (versus.py): which sender this run stands for
    # and under which condition. Runs sharing a condition are compared.
    sender: str | None = None
    condition: str | None = None

    @property
    def total_s(self) -> float:
        return self.idle_before_s + self.load_s + self.idle_after_s

    @property
    def cap_bps(self) -> float | None:
        if self.cap_fraction is None:
            return None
        return self.cap_fraction * self.link.payload_capacity_bps


SCENARIOS: dict[str, Scenario] = {
    s.name: s
    for s in (
        Scenario("unthrottled", "Unthrottled upload (TCP CUBIC)"),
        Scenario("cap95", "Paced cap at 95% of capacity", cap_fraction=0.95, write_bytes=t.MSS),
        Scenario("cap80", "Paced cap at 80% of capacity", cap_fraction=0.80, write_bytes=t.MSS),
        Scenario("cap50", "Paced cap at 50% of capacity", cap_fraction=0.50, write_bytes=t.MSS),
        Scenario("cap80-bursty", "Bursty cap at 80% (128 KB writes)", cap_fraction=0.80),
        # netload sending a file at a fixed --rate, one scenario per pacing mode.
        Scenario("nl-user80", "netload at 80%, user pacing",
                 tool="netload", pacing="user", cap_fraction=0.80),
        Scenario("nl-kernel80", "netload at 80%, kernel pacing",
                 tool="netload", pacing="kernel", cap_fraction=0.80),
        Scenario("nl-both80", "netload at 80%, both",
                 tool="netload", pacing="both", cap_fraction=0.80),
        Scenario("nl-user95", "netload at 95%, user pacing",
                 tool="netload", pacing="user", cap_fraction=0.95),
        Scenario("nl-kernel95", "netload at 95%, kernel pacing",
                 tool="netload", pacing="kernel", cap_fraction=0.95),
        Scenario("nl-both95", "netload at 95%, both",
                 tool="netload", pacing="both", cap_fraction=0.95),
        # Measurement (M3): does netload's own delay estimate follow what the
        # independent probe sees? These need a queue to form.
        Scenario("nl-track-unlimited", "netload unlimited (queue swings 0 to 200 ms)",
                 tool="netload", measure="tracking"),
        Scenario("nl-track-creep", "netload at 102% (queue creeps up)",
                 tool="netload", cap_fraction=1.02, measure="tracking"),
        Scenario("nl-track-cross", "netload at 50% plus a 20 s competing upload",
                 tool="netload", cap_fraction=0.50, cross_start_s=20.0, cross_s=20.0,
                 measure="tracking"),
        Scenario("nl-track-quiet", "netload at 80% (no queue: control)",
                 tool="netload", cap_fraction=0.80, measure="control"),
        # Few packets per second: the receiver holds its acknowledgements back
        # waiting for a second packet, which inflates TCP's round-trip time.
        Scenario("nl-track-slow", "netload at 5% (no queue, sparse packets: control)",
                 tool="netload", cap_fraction=0.05, measure="control"),
        # Control (M4): netload choosing its own rate against a 15 ms budget.
        # The probe runs on for longer afterwards, in case the transfer is slow.
        Scenario("nl-adapt-steady", "netload adaptive, 20 Mbit/s link",
                 tool="netload", adaptive=True, measure="adapt", idle_after_s=25.0,
                 gates=("goodput", "p95"), p95_limit_ms=15.0, sender="netload", condition="steady"),
        Scenario("nl-adapt-5m", "netload adaptive, 5 Mbit/s link",
                 link=Link(rate_mbit=5.0), tool="netload", adaptive=True,
                 measure="adapt", idle_after_s=25.0, gates=("goodput", "p95")),
        Scenario("nl-adapt-50m", "netload adaptive, 50 Mbit/s link",
                 link=Link(rate_mbit=50.0), tool="netload", adaptive=True,
                 measure="adapt", idle_after_s=25.0, gates=("goodput", "p95")),
        # Conditions that change mid-transfer (M5). Each disturbance starts
        # 20 s into the transfer, once the rate has settled.
        Scenario("nl-adapt-halve", "netload adaptive, link halves for 20 s",
                 tool="netload", adaptive=True, measure="adapt", idle_after_s=30.0,
                 slow_start_s=20.0, slow_s=20.0, gates=("recovery", "p95"),
                 recovery_limit_s=5.0, sender="netload", condition="halve"),
        # Holding is the default since the fixes after the head-to-head
        # benchmark; before them it was yielding, and these two scenarios were
        # nl-adapt-cross (yield) and nl-adapt-cross-hold.
        Scenario("nl-adapt-cross", "netload adaptive plus a 20 s competing upload",
                 tool="netload", adaptive=True, measure="adapt", size_fraction=0.7,
                 cross_start_s=20.0, cross_s=20.0, idle_after_s=30.0,
                 gates=("recovery",), recovery_limit_s=5.0, sender="netload", condition="cross"),
        Scenario("nl-adapt-cross-yield", "netload adaptive (--crowded yield) plus a 20 s competing upload",
                 tool="netload", adaptive=True, measure="adapt-info", size_fraction=0.6,
                 crowded="yield", cross_start_s=20.0, cross_s=20.0, idle_after_s=30.0,
                 recovery_limit_s=20.0, sender="netload-yield", condition="cross"),
        # Two netload transfers: the second starts 20 s into the first and
        # the two overlap for about two minutes.
        Scenario("nl-adapt-two", "two netload transfers, the second starting 20 s in",
                 tool="netload", adaptive=True, measure="adapt", load_s=160.0, size_fraction=0.72,
                 cross_start_s=20.0, cross_s=120.0, cross_tool="netload", idle_after_s=60.0,
                 gates=("share",)),
        Scenario("nl-adapt-route", "netload adaptive, path gets 30 ms longer",
                 tool="netload", adaptive=True, measure="adapt", idle_after_s=30.0,
                 longer_at_s=20.0, longer_by_ms=30.0, gates=("recovery", "goodput"),
                 recovery_limit_s=10.0, sender="netload", condition="route"),
        Scenario("nl-adapt-jitter10", "netload adaptive, round trip jitters by 10 ms",
                 link=Link(jitter_ms=10.0), tool="netload", adaptive=True, measure="adapt",
                 idle_after_s=25.0, gates=("goodput", "p95")),
        Scenario("nl-adapt-jitter20", "netload adaptive, round trip jitters by 20 ms",
                 link=Link(jitter_ms=20.0), tool="netload", adaptive=True,
                 measure="adapt-info", idle_after_s=30.0, sender="netload", condition="jitter"),
        # A queue too short for delay to show (5 ms): only packet loss says
        # the link is full.
        Scenario("nl-adapt-shallow", "netload adaptive, 5 ms queue",
                 link=Link(queue_ms=5.0), tool="netload", adaptive=True,
                 measure="adapt-info", idle_after_s=45.0),
        # Stress: netload alone, in conditions outside the ones it was tuned
        # on. All for information: the point is to find where it breaks.
        Scenario("nl-stress-rtt100", "netload adaptive, 100 ms path",
                 link=Link(rtt_ms=100.0), tool="netload", adaptive=True,
                 measure="adapt-info", idle_after_s=45.0),
        Scenario("nl-stress-rtt300", "netload adaptive, 300 ms path",
                 link=Link(rtt_ms=300.0), tool="netload", adaptive=True,
                 measure="adapt-info", idle_after_s=60.0),
        Scenario("nl-stress-1m", "netload adaptive, 1 Mbit/s link",
                 link=Link(rate_mbit=1.0), tool="netload", adaptive=True,
                 measure="adapt-info", idle_after_s=45.0),
        Scenario("nl-stress-100m", "netload adaptive, 100 Mbit/s link",
                 link=Link(rate_mbit=100.0), tool="netload", adaptive=True,
                 measure="adapt-info", idle_after_s=45.0),
        # Before the fixes this ran at 6% of the link and its file was sized
        # for that (size_fraction 0.06).
        Scenario("nl-stress-loss1", "netload adaptive, 1% of packets lost at random",
                 link=Link(loss_pct=1.0), tool="netload", adaptive=True,
                 measure="adapt", size_fraction=0.40, idle_after_s=45.0,
                 gates=("goodput",), goodput_limit_pct=35.0,
                 sender="netload", condition="loss"),
        Scenario("nl-stress-budget5", "netload adaptive, 5 ms budget",
                 tool="netload", adaptive=True, measure="adapt-info", budget_ms=5.0,
                 idle_after_s=45.0),
        Scenario("nl-stress-budget30", "netload adaptive, 30 ms budget",
                 tool="netload", adaptive=True, measure="adapt-info", budget_ms=30.0,
                 idle_after_s=45.0),
        Scenario("nl-stress-bbr", "netload adaptive plus a 20 s competing BBR upload",
                 tool="netload", adaptive=True, measure="adapt-info", size_fraction=0.6,
                 cross_start_s=20.0, cross_s=20.0, cross_congestion_control="bbr",
                 idle_after_s=30.0, recovery_limit_s=20.0),
        Scenario("nl-stress-two", "two netload transfers at once",
                 tool="netload", adaptive=True, measure="adapt-info", size_fraction=0.7,
                 cross_start_s=20.0, cross_s=20.0, cross_tool="netload", idle_after_s=30.0),
        Scenario("nl-stress-long", "netload adaptive, 5 minute transfer",
                 tool="netload", adaptive=True, measure="adapt-info", load_s=300.0,
                 idle_after_s=60.0),
        # Interrupted transfers (resume.py): the file must arrive intact, the
        # transfer must pick up where the receiver's copy ends, and it must
        # be back to speed promptly.
        Scenario("nl-resume-outage10", "netload adaptive, path silent for 10 s",
                 tool="netload", adaptive=True, interrupt="outage", interrupt_s=10.0,
                 idle_after_s=45.0),
        Scenario("nl-resume-outage16", "netload adaptive, path silent for 16 s",
                 tool="netload", adaptive=True, interrupt="outage", interrupt_s=16.0,
                 idle_after_s=50.0),
        Scenario("nl-resume-outage45", "netload adaptive, path silent for 45 s",
                 tool="netload", adaptive=True, interrupt="outage", interrupt_s=45.0,
                 idle_after_s=80.0),
        Scenario("nl-resume-kill-sender", "netload adaptive, sender killed and run again",
                 tool="netload", adaptive=True, interrupt="kill-sender", interrupt_s=3.0,
                 idle_after_s=40.0),
        Scenario("nl-resume-kill-receiver", "netload adaptive, receiver killed and restarted",
                 tool="netload", adaptive=True, interrupt="kill-receiver", interrupt_s=5.0,
                 idle_after_s=40.0),
    )
}

# netload asking the kernel for BBR on its own connection (M7), through the
# conditions its default was tuned on: is BBR worth making the default?
for _base in ("nl-adapt-steady", "nl-adapt-halve", "nl-adapt-cross", "nl-adapt-route",
              "nl-adapt-jitter20", "nl-stress-loss1", "nl-adapt-two", "nl-resume-outage10"):
    _scn = SCENARIOS[_base]
    _name = "nl-bbr-" + _base.split("-", 2)[2]
    SCENARIOS[_name] = replace(
        _scn, name=_name, cc="bbr",
        description=_scn.description.replace("netload adaptive", "netload adaptive with BBR")
        .replace("two netload transfers", "two netload transfers with BBR"),
        sender="netload-bbr" if _scn.sender else None)

# Head to head (versus.py): other ways of sending the same upload, each put
# through the same five conditions as netload's own nl-adapt-* scenarios.
_SENDERS = (
    ("cubic", "Unthrottled CUBIC", {}),
    ("cap80", "Fixed cap at 80% of the link", {"cap_fraction": 0.80, "write_bytes": t.MSS}),
    ("bbr", "BBR", {"congestion_control": "bbr"}),
    ("vegas", "Vegas", {"congestion_control": "vegas"}),
    ("lp", "TCP-LP", {"congestion_control": "lp"}),
    ("cdg", "CDG", {"congestion_control": "cdg"}),
    ("codel", "CUBIC behind an fq_codel router", {"aqm": "fq_codel"}),
)
_CONDITIONS = (
    ("steady", "steady link", {}, {}),
    ("halve", "link halves for 20 s", {}, {"slow_start_s": 20.0, "slow_s": 20.0}),
    ("cross", "competing upload for 20 s", {}, {"cross_start_s": 20.0, "cross_s": 20.0}),
    ("route", "path gets 30 ms longer", {}, {"longer_at_s": 20.0, "longer_by_ms": 30.0}),
    ("jitter", "round trip jitters by 20 ms", {"jitter_ms": 20.0}, {}),
    ("loss", "1% of packets lost at random", {"loss_pct": 1.0}, {}),
)
for _sender, _label, _how in _SENDERS:
    _aqm = {"aqm": _how["aqm"]} if "aqm" in _how else {}
    _load = {key: value for key, value in _how.items() if key != "aqm"}
    for _cond, _what, _link, _events in _CONDITIONS:
        SCENARIOS[f"vs-{_sender}-{_cond}"] = Scenario(
            f"vs-{_sender}-{_cond}", f"{_label}, {_what}", link=Link(**_link, **_aqm),
            sender=_sender, condition=_cond, **_load, **_events)

# What `suite` runs when no scenarios are named: the iperf3 baselines.
BASELINES = [name for name, scn in SCENARIOS.items() if scn.tool == "iperf3" and not scn.sender]


class QueueSampler(threading.Thread):
    """Polls the bottleneck queue's counters at a fixed interval."""

    def __init__(self, interval_s: float = QUEUE_SAMPLE_INTERVAL_S):
        super().__init__(daemon=True)
        self.interval_s = interval_s
        self.rows: list[tuple[float, int, int, int]] = []
        self._halt = threading.Event()

    def run(self) -> None:
        # Sampling must be cheap, or it disturbs the link it is measuring:
        # enter the router's namespace once instead of on every sample.
        t.enter_namespace(t.ROUTER)
        while not self._halt.is_set():
            try:
                s = t.bottleneck_stats(already_in_router=True)
                self.rows.append(
                    (time.monotonic(), s["backlog_bytes"], s["drops"], s["sent_bytes"])
                )
            except Exception:
                pass  # the network is being torn down; the main thread reports errors
            self._halt.wait(self.interval_s)

    def stop(self) -> None:
        self._halt.set()
        if self.is_alive():
            self.join(timeout=5)


def wait_listening(namespace: str, proto_flag: str, port: int, timeout_s: float = 5.0) -> None:
    """Block until something in `namespace` listens on `port` (-t TCP, -u UDP)."""
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        out = t.ns(namespace, "ss", "-H", "-l", "-n", proto_flag,
                   "sport", "=", f":{port}", check=False).stdout
        if out.strip():
            return
        time.sleep(0.05)
    raise RuntimeError(f"nothing listening on port {port} in {namespace}")


def start_servers() -> list[subprocess.Popen]:
    dn = subprocess.DEVNULL
    procs = [
        subprocess.Popen(t.ns_cmd(t.SERVER, "irtt", "server", "-b", t.SERVER_IP),
                         stdout=dn, stderr=dn),
        subprocess.Popen(t.ns_cmd(t.SERVER, "iperf3", "-s", "-B", t.SERVER_IP),
                         stdout=dn, stderr=dn),
        # An iperf3 server takes one test at a time: the competing upload
        # gets its own, so it can run beside an iperf3 load.
        subprocess.Popen(t.ns_cmd(t.SERVER, "iperf3", "-s", "-B", t.SERVER_IP,
                                  "-p", str(IPERF_PORT + 1)), stdout=dn, stderr=dn),
    ]
    wait_listening(t.SERVER, "-u", IRTT_PORT)
    wait_listening(t.SERVER, "-t", IPERF_PORT)
    wait_listening(t.SERVER, "-t", IPERF_PORT + 1)
    return procs


def stop_all(procs: list[subprocess.Popen]) -> None:
    for p in procs:
        if p.poll() is None:
            p.terminate()
    for p in procs:
        try:
            p.wait(timeout=3)
        except subprocess.TimeoutExpired:
            p.kill()


def probe_cmd(duration_s: float, interval_ms: int, out_file: Path) -> list[str]:
    return t.ns_cmd(
        t.CLIENT, "irtt", "client",
        "-i", f"{interval_ms}ms", "-d", f"{duration_s:g}s",
        "-l", str(PROBE_PAYLOAD_BYTES), "-o", str(out_file), "-Q", t.SERVER_IP,
    )


def load_cmd(duration_s: float, congestion_control: str, cap_bps: float | None,
             write_bytes: int | None = None, port: int = IPERF_PORT) -> list[str]:
    cmd = ["iperf3", "-c", t.SERVER_IP, "-p", str(port), "-t", f"{duration_s:g}", "-i", "1",
           "-C", congestion_control, "-J"]
    if cap_bps is not None:
        cmd += ["-b", str(int(cap_bps))]
    if write_bytes is not None:
        cmd += ["-l", str(write_bytes)]
    return t.ns_cmd(t.CLIENT, *cmd)


def netload_binary() -> str:
    path = os.environ.get("NETLOAD_BIN", "")
    if not path or not os.access(path, os.X_OK):
        raise RuntimeError("netload scenarios need the binary: run `make build` and set "
                           "NETLOAD_BIN to its path (`make bench-netload` does both)")
    return path


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as f:
        while block := f.read(1 << 20):
            digest.update(block)
    return digest.hexdigest()


def tcp_retransmits(namespace: str) -> int:
    """Segments retransmitted by every TCP connection in `namespace` so far.
    Namespaces are created fresh for each run, so this counts one run."""
    lines = [line.split() for line in t.ns(namespace, "cat", "/proc/net/snmp").stdout.splitlines()
             if line.startswith("Tcp:")]
    names, values = lines[0], lines[1]
    return int(values[names.index("RetransSegs")])


class NetloadLoad:
    """netload as the load generator: a receiver in the server namespace and a
    file sized to take `load_s` seconds at the scenario's rate cap."""

    def __init__(self, scn: Scenario, port: int = NETLOAD_PORT, size_bytes: int | None = None):
        self.scn = scn
        self.port = port
        self.binary = netload_binary()
        # Memory-backed scratch space, so disk speed plays no part in the timing.
        base = "/dev/shm" if os.path.isdir("/dev/shm") else None
        self.work = Path(tempfile.mkdtemp(prefix="netload-bench-", dir=base))
        self.source = self.work / "payload.bin"
        self.dest_dir = self.work / "received"
        self.dest_dir.mkdir()
        self.telemetry = self.work / "telemetry.jsonl"
        # No cap means netload sends as fast as TCP allows (fixed), or picks
        # its own rate with no ceiling (adaptive).
        self.rate_bps = None if scn.cap_bps is None else int(scn.cap_bps)
        # Sized to take `load_s` seconds: at the cap, or at the link's capacity
        # if the cap is absent or above it; an adaptive run, at the share of
        # the capacity it is expected to reach.
        capacity = scn.link.payload_capacity_bps
        if size_bytes is not None:
            size = size_bytes
        elif scn.adaptive:
            size = int(scn.size_fraction * capacity * scn.load_s / 8)
        else:
            size = int(min(self.rate_bps or capacity, capacity) * scn.load_s / 8)
        with open(self.source, "wb") as f:
            remaining = size
            while remaining > 0:
                block = os.urandom(min(remaining, 1 << 20))
                f.write(block)
                remaining -= len(block)
        self.env = dict(os.environ, NETLOAD_TOKEN=NETLOAD_TOKEN)

    def start_receiver(self) -> subprocess.Popen:
        proc = subprocess.Popen(
            t.ns_cmd(t.SERVER, self.binary, "recv",
                     "--listen", f"{t.SERVER_IP}:{self.port}", "--dir", str(self.dest_dir)),
            env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        wait_listening(t.SERVER, "-t", self.port)
        return proc

    def command(self, telemetry: Path | None = None) -> list[str]:
        # --direct: the bench starts the receiver itself, with a token. (The
        # connection is encrypted either way; there is no other kind.)
        cmd = [self.binary, "send", "--direct", "--json", "--telemetry", str(telemetry or self.telemetry),
               "--pacing", self.scn.pacing or "user", "--port", str(self.port)]
        if self.scn.cc:
            cmd += ["--cc", self.scn.cc]
        if not self.scn.adaptive:
            cmd.append("--fixed")
        else:
            if self.scn.crowded:
                cmd += ["--crowded", self.scn.crowded]
            if self.scn.budget_ms is not None:
                cmd += ["--budget", f"{self.scn.budget_ms:g}ms"]
        if self.rate_bps is not None:
            cmd += ["--rate", str(self.rate_bps)]
        return t.ns_cmd(t.CLIENT, *cmd, str(self.source), f"{t.SERVER_IP}:")

    def send(self) -> subprocess.CompletedProcess:
        return subprocess.run(self.command(), env=self.env, text=True, capture_output=True,
                              timeout=self.scn.load_s * 3 + 60)

    def send_killed_and_rerun(self, kill_after_s: float, pause_s: float,
                              event: dict) -> subprocess.CompletedProcess:
        """Start the upload, kill it `kill_after_s` seconds in, and `pause_s`
        seconds later run the very same command again. Returns the second
        run; what the first one recorded is kept as telemetry-first.jsonl."""
        self.first_telemetry = self.work / "telemetry-first.jsonl"
        first = subprocess.Popen(self.command(self.first_telemetry), env=self.env,
                                 stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        time.sleep(kill_after_s)
        first.kill()  # `ip netns exec` replaces itself with netload, so this is netload
        first.wait()
        event["start"] = time.monotonic()
        time.sleep(pause_s)
        # What the receiver was left holding, once the bytes in flight at the
        # kill have reached it.
        partial = self.dest_dir / (self.source.name + ".netload-partial")
        event["partial_bytes"] = partial.stat().st_size if partial.is_file() else 0
        event["end"] = time.monotonic()
        return self.send()

    def save_telemetry(self, out_dir: Path, name: str = "telemetry.jsonl") -> None:
        # Written to memory during the run so that a slow disk plays no part;
        # copied next to the other results afterwards.
        if self.telemetry.is_file():
            shutil.copyfile(self.telemetry, out_dir / name)
        first = getattr(self, "first_telemetry", None)
        if first is not None and first.is_file():
            shutil.copyfile(first, out_dir / "telemetry-first.jsonl")

    def byte_identical(self) -> bool:
        received = self.dest_dir / self.source.name
        return received.is_file() and sha256_file(received) == sha256_file(self.source)

    def cleanup(self) -> None:
        shutil.rmtree(self.work, ignore_errors=True)


def run_scenario(scn: Scenario, out_dir: Path) -> dict:
    """Run `scn` on a freshly built network and write raw results to `out_dir`."""
    t.require_root()
    out_dir.mkdir(parents=True, exist_ok=True)
    procs: list[subprocess.Popen] = []
    sampler = QueueSampler()
    netload = NetloadLoad(scn) if scn.tool == "netload" else None
    second = None  # a second netload transfer, as the competing upload
    if scn.cross_tool == "netload" and scn.cross_start_s is not None:
        second = NetloadLoad(scn, port=NETLOAD_PORT + 1, size_bytes=int(
            0.45 * scn.link.payload_capacity_bps * scn.cross_s / 8))
    extra: dict = {}

    t.up(scn.link)  # fresh namespaces every run: no TCP state carries over
    try:
        procs += start_servers()
        if netload:
            receiver = netload.start_receiver()
            procs.append(receiver)
        if second:
            procs.append(second.start_receiver())
        sampler.start()

        # All timing uses the monotonic clock: in a VM the wall clock can be
        # stepped mid-run (seen on WSL2: +1.5 s every ~30 s). The probe tool
        # reports its own monotonic times from a different origin, so record
        # one wall/monotonic pair here to line the two up (see analyze.py).
        clock_anchor = {"wall": time.time(), "mono": time.monotonic()}
        probe = subprocess.Popen(
            probe_cmd(scn.total_s, scn.probe_interval_ms, out_dir / "irtt.json"),
            stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True,
        )
        procs.append(probe)
        probe_start = time.monotonic()

        time.sleep(scn.idle_before_s)

        load_start = time.monotonic()
        timers: list[threading.Timer] = []
        events: dict = {}

        def at(delay_s: float, action) -> None:
            timer = threading.Timer(delay_s, action)
            timer.daemon = True
            timer.start()
            timers.append(timer)

        # Changes to the link mid-run. Each records when it really happened:
        # a timer can fire late on a busy machine.
        if scn.slow_start_s is not None and scn.slow_s > 0:
            slow = events["slow"] = {
                "rate_mbit": scn.link.rate_mbit * scn.slow_fraction,
                "payload_capacity_bps": scn.link.payload_capacity_bps * scn.slow_fraction}

            def slow_down() -> None:
                t.set_rate(scn.link, slow["rate_mbit"])
                slow["start"] = time.monotonic()

            def speed_up() -> None:
                t.set_rate(scn.link, scn.link.rate_mbit)
                slow["end"] = time.monotonic()
            at(scn.slow_start_s, slow_down)
            at(scn.slow_start_s + scn.slow_s, speed_up)
        if scn.longer_at_s is not None and scn.longer_by_ms > 0:
            longer = events["longer"] = {"by_ms": scn.longer_by_ms}

            def lengthen() -> None:
                longer["before"] = time.monotonic()
                t.set_extra_delay(scn.link, scn.longer_by_ms)
                longer["after"] = time.monotonic()
            at(scn.longer_at_s, lengthen)

        interrupt = None
        if netload and scn.interrupt:
            interrupt = events["interrupt"] = {"kind": scn.interrupt}
        if interrupt and scn.interrupt == "outage":
            def cut() -> None:
                t.set_outage(True)
                interrupt["start"] = time.monotonic()

            def restore() -> None:
                t.set_outage(False)
                interrupt["end"] = time.monotonic()
            at(scn.interrupt_at_s, cut)
            at(scn.interrupt_at_s + scn.interrupt_s, restore)
        elif interrupt and scn.interrupt == "kill-receiver":
            def restart_receiver() -> None:
                receiver.kill()  # `ip netns exec` replaces itself with netload
                receiver.wait()
                interrupt["start"] = time.monotonic()
                time.sleep(scn.interrupt_s)
                procs.append(netload.start_receiver())
                interrupt["end"] = time.monotonic()
            at(scn.interrupt_at_s, restart_receiver)

        cross_timer = None
        if second:
            # Not recorded as "cross": the delay while both run is netload's
            # own doing and is judged like the rest of the transfer.
            both = extra["second"] = {}

            def send_second() -> None:
                both["start"] = time.monotonic()
                result = second.send()
                both["end"] = time.monotonic()
                both["ok"] = result.returncode == 0
                (out_dir / "netload2.json").write_text(result.stdout)
            at(scn.cross_start_s, send_second)
        elif scn.cross_start_s is not None and scn.cross_s > 0:
            def start_cross() -> None:
                procs.append(subprocess.Popen(
                    load_cmd(scn.cross_s, scn.cross_congestion_control, None, port=IPERF_PORT + 1),
                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL))
            cross_timer = threading.Timer(scn.cross_start_s, start_cross)
            cross_timer.daemon = True
            cross_timer.start()
            extra["cross"] = {"start": load_start + scn.cross_start_s,
                              "end": load_start + scn.cross_start_s + scn.cross_s}
        if netload:
            try:
                if scn.interrupt == "kill-sender":
                    load = netload.send_killed_and_rerun(scn.interrupt_at_s, scn.interrupt_s, interrupt)
                else:
                    load = netload.send()
            except subprocess.TimeoutExpired as late:
                # Keep what it recorded: how slow it was is the finding.
                netload.save_telemetry(out_dir)
                raise RuntimeError(f"netload did not finish within {late.timeout:g} s") from None
        else:
            load = subprocess.run(
                load_cmd(scn.load_s, scn.congestion_control, scn.cap_bps, scn.write_bytes),
                text=True, capture_output=True,
            )
        load_end = time.monotonic()
        (out_dir / f"{scn.tool}.json").write_text(load.stdout)
        if load.returncode != 0:
            raise RuntimeError(f"load generator failed: {load.stderr or load.stdout}")
        if cross_timer:
            cross_timer.cancel()
        for timer in timers:
            timer.cancel()
        if events:
            extra["events"] = events
        if netload:
            netload.save_telemetry(out_dir)
            extra.update(retransmits=tcp_retransmits(t.CLIENT),
                         byte_identical=netload.byte_identical())
        if second:
            # The second transfer may outlast the first.
            for timer in timers:
                timer.join(timeout=scn.load_s * 3 + 60)
            second.save_telemetry(out_dir, "telemetry2.jsonl")

        try:
            # The probe runs for a fixed time from its own start, however
            # long the load took.
            left = scn.total_s - (time.monotonic() - probe_start)
            probe.wait(timeout=max(left, 0.0) + 30)
        except subprocess.TimeoutExpired:
            raise RuntimeError("latency probe did not finish")
        if probe.returncode != 0:
            raise RuntimeError(f"latency probe failed: {probe.stderr.read()}")
    finally:
        sampler.stop()
        stop_all(procs)
        t.down()
        if netload:
            netload.cleanup()
        if second:
            second.cleanup()

    with open(out_dir / "queue.csv", "w", newline="") as f:
        w = csv.writer(f)
        w.writerow(["time_s", "backlog_bytes", "drops", "sent_bytes"])
        w.writerows(sampler.rows)

    meta = {
        "scenario": asdict(scn),
        "cap_bps": scn.cap_bps,
        "payload_capacity_bps": scn.link.payload_capacity_bps,
        "queue_bytes": scn.link.queue_bytes,
        "clock_anchor": clock_anchor,
        "probe_start": probe_start,
        "load_start": load_start,
        "load_end": load_end,
        **extra,
    }
    (out_dir / "meta.json").write_text(json.dumps(meta, indent=2))
    return meta
