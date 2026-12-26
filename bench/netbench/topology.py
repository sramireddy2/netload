"""The emulated network: three namespaces joined by virtual links.

    client (nl-c0) ---- (nl-rc) router (nl-rs) ---- (nl-s0) server

* The bottleneck is on the router's server-facing interface (nl-rs): an HTB
  rate limit with a byte-counted FIFO behind it. It has to be on a forwarding
  hop: a limit on the sending host itself would be hidden by TCP Small Queues.
* The whole base round-trip delay is on the router's client-facing interface
  (nl-rc), i.e. on the return path. Only round trips are measured, so it does
  not matter which direction carries the delay.
* Segmentation offloads are off everywhere, so packets are MTU-sized as on a
  real link and the byte/packet accounting of the queue is meaningful.

Everything here needs root.
"""

from __future__ import annotations

import json
import os
import signal
import subprocess
from dataclasses import dataclass

CLIENT, ROUTER, SERVER = "nl-client", "nl-router", "nl-server"

DEV_CLIENT = "nl-c0"    # in client, faces router
DEV_ROUTER_C = "nl-rc"  # in router, faces client (return-path delay lives here)
DEV_ROUTER_S = "nl-rs"  # in router, faces server (the bottleneck lives here)
DEV_SERVER = "nl-s0"    # in server, faces router

CLIENT_IP = "10.77.1.2"
ROUTER_CLIENT_IP = "10.77.1.1"
ROUTER_SERVER_IP = "10.77.2.1"
SERVER_IP = "10.77.2.2"

MTU = 1500
ETH_HEADER = 14
# TCP payload per full packet: MTU minus IP (20), TCP (20) and timestamps (12).
MSS = MTU - 20 - 20 - 12
FRAME = MTU + ETH_HEADER  # bytes the rate limiter charges per full packet


@dataclass(frozen=True)
class Link:
    """Bottleneck parameters."""

    rate_mbit: float = 20.0   # rate limit, counted on whole frames
    rtt_ms: float = 20.0      # base round-trip time with an empty queue
    queue_ms: float = 200.0   # FIFO depth, expressed as drain time at rate_mbit
    # Rate limiter's burst allowance, as time at rate_mbit. The limiter refills
    # on timer wake-ups; in a VM those can be several ms late, and any refill
    # beyond the burst size is lost. Measured on WSL2 under a saturating
    # upload: 1 ms carried 82% of the configured rate, 5 ms 99.2%, 20 ms 100%.
    # 10 ms keeps the rate honest while letting at most 10 ms of traffic skip
    # the queue after an idle spell.
    burst_ms: float = 10.0
    # Every packet on the return path is delayed by a random extra of up to
    # this much (uniform), so `rtt_ms` stays the shortest round trip.
    jitter_ms: float = 0.0
    # How the bottleneck queues: "fifo" (drop-tail, what cheap routers do) or
    # "fq_codel" (a queue per flow, each kept short: a router that manages
    # its queue).
    aqm: str = "fifo"
    # Share of the packets leaving the client that are lost at random,
    # whatever the load: loss that does not mean the link is full.
    loss_pct: float = 0.0

    @property
    def idle_rtt_ms(self) -> float:
        """The typical (median) round trip with an empty queue."""
        return self.rtt_ms + self.jitter_ms / 2

    @property
    def rate_bps(self) -> float:
        return self.rate_mbit * 1e6

    @property
    def burst_bytes(self) -> int:
        return max(3 * FRAME, int(self.rate_bps / 8 * self.burst_ms / 1000))

    @property
    def queue_bytes(self) -> int:
        return int(self.rate_bps / 8 * self.queue_ms / 1000)

    @property
    def payload_capacity_bps(self) -> float:
        """The most TCP payload a single flow can deliver: rate minus headers."""
        return self.rate_bps * MSS / FRAME

    def backlog_to_ms(self, backlog_bytes: float) -> float:
        """Time a packet arriving behind `backlog_bytes` waits in the queue."""
        return backlog_bytes * 8 / self.rate_bps * 1000


def require_root() -> None:
    if os.geteuid() != 0:
        raise SystemExit(
            "netbench needs root to create network namespaces.\n"
            "From Windows:  wsl -d Ubuntu-24.04 -u root make bench\n"
            "From Linux:    sudo make bench"
        )


def sh(*args: str, check: bool = True) -> subprocess.CompletedProcess:
    return subprocess.run(list(args), check=check, text=True, capture_output=True)


def ns_cmd(namespace: str, *args: str) -> list[str]:
    """Argument list that runs `args` inside `namespace`."""
    return ["ip", "netns", "exec", namespace, *args]


def ns(namespace: str, *args: str, check: bool = True) -> subprocess.CompletedProcess:
    return sh(*ns_cmd(namespace, *args), check=check)


def down() -> None:
    """Remove the test network, killing anything still running inside it."""
    existing = sh("ip", "netns", "list").stdout
    for name in (CLIENT, ROUTER, SERVER):
        if name not in existing:
            continue
        for pid in sh("ip", "netns", "pids", name, check=False).stdout.split():
            try:
                os.kill(int(pid), signal.SIGKILL)
            except ProcessLookupError:
                pass
        sh("ip", "netns", "del", name, check=False)


def up(link: Link) -> None:
    """Create the test network from scratch (any previous one is removed)."""
    down()
    for name in (CLIENT, ROUTER, SERVER):
        sh("ip", "netns", "add", name)
        ns(name, "ip", "link", "set", "lo", "up")

    sh("ip", "link", "add", DEV_CLIENT, "netns", CLIENT,
       "type", "veth", "peer", "name", DEV_ROUTER_C, "netns", ROUTER)
    sh("ip", "link", "add", DEV_SERVER, "netns", SERVER,
       "type", "veth", "peer", "name", DEV_ROUTER_S, "netns", ROUTER)

    for name, dev, addr in (
        (CLIENT, DEV_CLIENT, CLIENT_IP),
        (ROUTER, DEV_ROUTER_C, ROUTER_CLIENT_IP),
        (ROUTER, DEV_ROUTER_S, ROUTER_SERVER_IP),
        (SERVER, DEV_SERVER, SERVER_IP),
    ):
        # Offloads off before traffic flows, so every packet is MTU-sized.
        ns(name, "ethtool", "-K", dev, "tso", "off", "gso", "off", "gro", "off")
        ns(name, "ip", "addr", "add", f"{addr}/24", "dev", dev)
        ns(name, "ip", "link", "set", dev, "up")

    ns(CLIENT, "ip", "route", "add", "default", "via", ROUTER_CLIENT_IP)
    ns(SERVER, "ip", "route", "add", "default", "via", ROUTER_SERVER_IP)
    ns(ROUTER, "sysctl", "-qw", "net.ipv4.ip_forward=1")

    _shape(link)


def _shape(link: Link) -> None:
    rate = f"{int(link.rate_bps)}bit"
    burst = f"{link.burst_bytes}b"

    tc = ("tc",)
    ns(ROUTER, *tc, "qdisc", "add", "dev", DEV_ROUTER_S, "root", "handle", "1:",
       "htb", "default", "10")
    ns(ROUTER, *tc, "class", "add", "dev", DEV_ROUTER_S, "parent", "1:",
       "classid", "1:10", "htb", "rate", rate, "ceil", rate,
       "burst", burst, "cburst", burst, "quantum", str(FRAME))
    if link.aqm == "fq_codel":
        # Default target (5 ms) and interval (100 ms); the same memory as the FIFO.
        queue = ["fq_codel", "limit", str(max(link.queue_bytes // FRAME, 64)),
                 "memory_limit", str(link.queue_bytes)]
    elif link.aqm == "fifo":
        queue = ["bfifo", "limit", str(link.queue_bytes)]
    else:
        raise ValueError(f"unknown queue type {link.aqm!r}")
    ns(ROUTER, *tc, "qdisc", "add", "dev", DEV_ROUTER_S, "parent", "1:10", "handle", "10:", *queue)
    if link.loss_pct > 0:
        ns(CLIENT, *tc, "qdisc", "add", "dev", DEV_CLIENT, "root",
           "netem", "loss", f"{link.loss_pct}%", "limit", "10000")

    ns(ROUTER, *tc, "qdisc", "add", "dev", DEV_ROUTER_C, "root", *_netem(link, 0.0))


def _netem(link: Link, extra_ms: float) -> list[str]:
    """netem arguments for the return path: the base delay, plus `extra_ms`,
    plus the link's jitter."""
    half = link.jitter_ms / 2
    args = ["netem", "delay", f"{link.rtt_ms + extra_ms + half}ms"]
    if half > 0:
        args.append(f"{half}ms")  # uniform within +/- half
    return args + ["limit", "10000"]


def set_rate(link: Link, rate_mbit: float) -> None:
    """Change the bottleneck's rate mid-run. The queue keeps its size in
    bytes, as a real buffer would."""
    changed = Link(rate_mbit=rate_mbit, burst_ms=link.burst_ms)
    rate, burst = f"{int(changed.rate_bps)}bit", f"{changed.burst_bytes}b"
    ns(ROUTER, "tc", "class", "change", "dev", DEV_ROUTER_S, "parent", "1:",
       "classid", "1:10", "htb", "rate", rate, "ceil", rate,
       "burst", burst, "cburst", burst, "quantum", str(FRAME))


def set_outage(on: bool) -> None:
    """Cut the path between client and server, or restore it. While it is
    cut the router drops their packets, both ways, and sends nothing back:
    a link that has gone silent, not one that reports an error."""
    for address in (CLIENT_IP, SERVER_IP):
        ns(ROUTER, "ip", "route", "add" if on else "del", "blackhole", f"{address}/32")


def set_extra_delay(link: Link, extra_ms: float) -> None:
    """Make the path `extra_ms` longer mid-run (a route change)."""
    ns(ROUTER, "tc", "qdisc", "change", "dev", DEV_ROUTER_C, "root", *_netem(link, extra_ms))


def enter_namespace(name: str) -> None:
    """Move the calling thread (only) into network namespace `name`.

    Commands the thread starts afterwards run inside that namespace without
    the cost of `ip netns exec`, which matters for anything run many times a
    second while a measurement is in progress.
    """
    fd = os.open(f"/run/netns/{name}", os.O_RDONLY)
    try:
        os.setns(fd, os.CLONE_NEWNET)
    finally:
        os.close(fd)


def bottleneck_stats(already_in_router: bool = False) -> dict:
    """Counters of the bottleneck queue: backlog (bytes), drops, bytes sent."""
    cmd = ("tc", "-s", "-j", "qdisc", "show", "dev", DEV_ROUTER_S)
    out = (sh(*cmd) if already_in_router else ns(ROUTER, *cmd)).stdout
    for qdisc in json.loads(out):
        if qdisc.get("kind") in ("bfifo", "fq_codel"):
            return {
                "backlog_bytes": qdisc.get("backlog", 0),
                "drops": qdisc.get("drops", 0),
                "sent_bytes": qdisc.get("bytes", 0),
                "sent_packets": qdisc.get("packets", 0),
            }
    raise RuntimeError("bottleneck queue not found; is the network up?")


def offloads_off() -> bool:
    """True if segmentation offloads are off on every interface."""
    for name, dev in (
        (CLIENT, DEV_CLIENT), (ROUTER, DEV_ROUTER_C),
        (ROUTER, DEV_ROUTER_S), (SERVER, DEV_SERVER),
    ):
        features = ns(name, "ethtool", "-k", dev).stdout
        for line in features.splitlines():
            key, _, value = line.partition(":")
            if key.strip() in ("tcp-segmentation-offload",
                               "generic-segmentation-offload",
                               "generic-receive-offload"):
                if not value.strip().startswith("off"):
                    return False
    return True
