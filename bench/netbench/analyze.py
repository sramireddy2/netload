"""Turn one run's raw output into a summary.

Definitions (see bench/README.md):

* idle round trip  - median probe RTT before the load starts
* added latency    - probe RTT during the load minus the idle round trip,
                     over the whole load phase including start-up
* goodput          - bytes the receiver got, divided by the load duration
* capacity         - the link rate minus per-packet headers: the most payload
                     any single TCP flow could deliver
"""

from __future__ import annotations

import csv
import json
from pathlib import Path

from .topology import Link
from .control import control
from .resume import resume
from .tracking import track
from .versus import versus

# How far the measured idle round trip may sit above the configured one.
IDLE_RTT_TOLERANCE_MS = 2.0
# A probe sent late is still measured correctly (from its real send time), so
# occasional late sends only make the sampling uneven. Flag a run only when
# they are frequent enough to suggest the machine was stalling.
PROBE_TIMER_MISS_LIMIT_PCT = 5.0
# How late, on average, the probe's 20 ms timer fired. This is a direct reading
# of how well the machine was keeping time. On this VM a quiet run shows
# 0.3-0.65 ms; a run during which the host stalled the VM showed 2.1 ms, with
# jittery latency before the upload even started and a sender unable to hold
# its rate. Such a run measures the machine, not the transfer.
PROBE_TIMER_ERROR_LIMIT_MS = 1.0
# The average can hide a stall that lasts a few seconds. So also look at each
# 5 s stretch on its own: how far, on average, the gaps between probes were
# from the intended interval. Quiet runs stay under 1.3 ms in their worst
# stretch; a run that was clean for 30 s and then disturbed (true added
# latency p50 of 7 ms with an empty queue) read 4.4 ms.
PROBE_STALL_WINDOW_S = 5.0
PROBE_STALL_LIMIT_MS = 2.0


def worst_probe_stretch_ms(samples: list[tuple[float, float | None]], interval_ms: float) -> float:
    """The largest mean deviation of probe send gaps from `interval_ms` over
    any PROBE_STALL_WINDOW_S stretch of the run."""
    sent = [s for s, _ in samples]
    if len(sent) < 3:
        return 0.0
    worst, total, count = 0.0, 0.0, 0
    window_end = sent[0] + PROBE_STALL_WINDOW_S
    for prev, cur in zip(sent, sent[1:]):
        if cur >= window_end:
            if count:
                worst = max(worst, total / count)
            total, count = 0.0, 0
            while cur >= window_end:
                window_end += PROBE_STALL_WINDOW_S
        total += abs((cur - prev) * 1e3 - interval_ms)
        count += 1
    # A final partial stretch counts only if it is at least half a window.
    if count * interval_ms / 1e3 >= PROBE_STALL_WINDOW_S / 2:
        worst = max(worst, total / count)
    return worst


def percentile(sorted_values: list[float], p: float) -> float:
    """p-th percentile (0-100) by linear interpolation between ranks."""
    if not sorted_values:
        return float("nan")
    k = (len(sorted_values) - 1) * p / 100
    lo = int(k)
    hi = min(lo + 1, len(sorted_values) - 1)
    return sorted_values[lo] + (sorted_values[hi] - sorted_values[lo]) * (k - lo)


def load_probe(run_dir: Path, clock_anchor: dict) -> tuple[list[tuple[float, float | None]], dict]:
    """Probe samples as (send time on the runner's monotonic clock, RTT in ms
    or None if lost).

    The probe tool's monotonic times start from its own origin. Its first
    sample also carries a wall-clock time, and the runner recorded a
    wall/monotonic pair just before starting it; together they give the offset
    between the two monotonic clocks. Only that one short interval relies on
    the wall clock; `anchor_gap_s` in the returned stats is its length, and a
    value outside a second or so means the wall clock was stepped during it.
    """
    data = json.loads((run_dir / "irtt.json").read_text())
    trips = data["round_trips"]
    stats = dict(data["stats"])
    if not trips:
        return [], stats
    first = trips[0]["timestamps"]["client"]["send"]
    gap = first["wall"] / 1e9 - clock_anchor["wall"]
    offset = clock_anchor["mono"] + gap - first["monotonic"] / 1e9
    stats["anchor_gap_s"] = gap

    samples = []
    for rt in trips:
        sent = rt["timestamps"]["client"]["send"]["monotonic"] / 1e9 + offset
        lost = rt.get("lost", "false") != "false"
        samples.append((sent, None if lost else rt["delay"]["rtt"] / 1e6))
    return samples, stats


def path_corrected(samples: list[tuple[float, float | None]],
                   meta: dict) -> list[tuple[float, float | None]]:
    """The probe's round trips with a mid-run path change taken out.

    When a scenario makes the path itself longer, the extra round trip is not
    delay anyone's traffic "added": after the change, the longer path is the
    new idle value. Samples sent after it have the extra subtracted; the few
    in flight while it was applied belong to neither path and are dropped.
    """
    longer = (meta.get("events") or {}).get("longer")
    if not longer or "after" not in longer:
        return samples
    out = []
    for sent, rtt in samples:
        if longer["before"] - 0.1 <= sent <= longer["after"] + 0.1:
            continue
        if rtt is not None and sent > longer["after"]:
            rtt -= longer["by_ms"]
        out.append((sent, rtt))
    return out


def load_queue(run_dir: Path) -> list[dict]:
    with open(run_dir / "queue.csv", newline="") as f:
        return [{k: float(v) for k, v in row.items()} for row in csv.DictReader(f)]


def summarize(run_dir: Path) -> dict:
    meta = json.loads((run_dir / "meta.json").read_text())
    scn = meta["scenario"]
    link = Link(**scn["link"])
    probe_start, load_start, load_end = meta["probe_start"], meta["load_start"], meta["load_end"]

    samples, probe_stats = load_probe(run_dir, meta["clock_anchor"])
    queue = load_queue(run_dir)
    tool = scn.get("tool", "iperf3")

    # Idle baseline: skip the first second (ARP, handshakes) and the last half
    # second before the load starts.
    idle = sorted(r for s, r in samples
                  if r is not None and probe_start + 1.0 <= s <= load_start - 0.5)
    idle_rtt = percentile(idle, 50)

    # From here on "added delay" is measured against the path as it was at
    # the time (see path_corrected).
    samples = path_corrected(samples, meta)
    during = [(s, r) for s, r in samples if load_start <= s <= load_end]
    received = sorted(r - idle_rtt for _, r in during if r is not None)
    lost = sum(1 for _, r in during if r is None)

    # Note: the load phase ends when the load generator exits, which is after
    # its last bytes have drained through the queue. So the drain is part of
    # the load phase, and there is no separate "recovery time" to measure here.
    problems = []
    if tool == "netload":
        # netload reports the file size and the time from its first data byte
        # to the receiver's confirmation that the file arrived intact.
        result = json.loads((run_dir / "netload.json").read_text())
        goodput_bps = result["bytes"] * 8 / result["seconds"]
        retransmits = meta.get("retransmits", 0)
        if not meta.get("byte_identical", False):
            problems.append("received file is not identical to the one sent")
    else:
        end = json.loads((run_dir / "iperf3.json").read_text())["end"]
        goodput_bps = end["sum_received"]["bytes"] * 8 / end["sum_sent"]["seconds"]
        retransmits = end["sum_sent"].get("retransmits", 0)

    q_during = [q for q in queue if load_start <= q["time_s"] <= load_end]
    backlogs = [q["backlog_bytes"] for q in q_during] or [0.0]
    drops = (q_during[-1]["drops"] - q_during[0]["drops"]) if q_during else 0

    if not idle:
        problems.append("no idle probe samples")
    elif not (link.idle_rtt_ms - 0.5 - link.jitter_ms / 4
              <= idle_rtt <= link.idle_rtt_ms + IDLE_RTT_TOLERANCE_MS + link.jitter_ms / 4):
        problems.append(f"idle round trip {idle_rtt:.1f} ms, configured {link.idle_rtt_ms:g} ms")
    if max(backlogs) > link.queue_bytes:
        problems.append("queue backlog exceeded its configured limit")
    expected_queue_samples = (load_end - load_start) / 0.1
    if len(q_during) < 0.5 * expected_queue_samples:
        problems.append("queue was sampled less than half as often as intended")
    if probe_stats.get("timer_miss_percent", 0) > PROBE_TIMER_MISS_LIMIT_PCT:
        problems.append(f"probe missed {probe_stats['timer_miss_percent']:.1f}% of its send times")
    timer_error_ms = probe_stats.get("timer_error", {}).get("mean", 0) / 1e6
    if timer_error_ms > PROBE_TIMER_ERROR_LIMIT_MS:
        problems.append(f"machine was stalling: probe timers fired {timer_error_ms:.1f} ms late "
                        f"on average (limit {PROBE_TIMER_ERROR_LIMIT_MS:g} ms)")
    worst_stretch_ms = worst_probe_stretch_ms(samples, scn.get("probe_interval_ms", 20))
    if worst_stretch_ms > PROBE_STALL_LIMIT_MS and timer_error_ms <= PROBE_TIMER_ERROR_LIMIT_MS:
        problems.append(f"machine stalled for part of the run: in the worst "
                        f"{PROBE_STALL_WINDOW_S:g} s, probes left {worst_stretch_ms:.1f} ms off "
                        f"schedule on average (limit {PROBE_STALL_LIMIT_MS:g} ms)")
    if not (0.0 <= probe_stats.get("anchor_gap_s", 0.0) <= 2.0):
        problems.append("wall clock was stepped while the probe was starting; "
                        "probe times may be misaligned")

    # A transfer that was interrupted on purpose is judged on how it came
    # back (resume.py), not on its tracking or steering: those assume one
    # unbroken connection.
    interrupted = bool(scn.get("interrupt"))
    resumed = resume(run_dir, meta, samples, idle_rtt, queue) if interrupted and idle else None
    if resumed:
        problems += resumed.pop("problems")
    # netload's own delay estimates against the probe flow (tracking.py).
    tracking = (track(run_dir, meta, samples, idle_rtt)
                if tool == "netload" and idle and not interrupted else None)
    if tracking:
        problems += tracking.pop("problems")
    elif scn.get("measure"):
        problems.append("no telemetry was recorded for a measurement scenario")
    # How netload steered its rate, if it did (control.py).
    steering = (control(run_dir, meta, samples, idle_rtt, goodput_bps)
                if tool == "netload" and idle and not interrupted else None)
    if steering:
        problems += steering.pop("problems")
    elif scn.get("adaptive") and not interrupted:
        problems.append("an adaptive scenario recorded no rate decisions")

    return {
        "scenario": scn["name"],
        "description": scn["description"],
        "tool": tool,
        "pacing": scn.get("pacing"),
        "byte_identical": meta.get("byte_identical"),
        "goodput_pct_of_cap": (None if meta["cap_bps"] is None
                               else 100 * goodput_bps / meta["cap_bps"]),
        "link": scn["link"],
        "cap_mbit": None if meta["cap_bps"] is None else meta["cap_bps"] / 1e6,
        "capacity_mbit": meta["payload_capacity_bps"] / 1e6,
        "idle_rtt_ms": idle_rtt,
        "goodput_mbit": goodput_bps / 1e6,
        "goodput_pct_of_capacity": 100 * goodput_bps / meta["payload_capacity_bps"],
        "added_latency_ms": {
            "p50": percentile(received, 50),
            "p95": percentile(received, 95),
            "p99": percentile(received, 99),
            "max": received[-1] if received else float("nan"),
        },
        "probe_samples": len(during),
        "probe_loss_pct": 100 * lost / len(during) if during else float("nan"),
        "probe_timer_miss_pct": probe_stats.get("timer_miss_percent", 0.0),
        "probe_timer_error_ms": timer_error_ms,
        "probe_worst_stretch_ms": worst_stretch_ms,
        "retransmits": retransmits,
        "queue_peak_ms": link.backlog_to_ms(max(backlogs)),
        "queue_mean_ms": link.backlog_to_ms(sum(backlogs) / len(backlogs)),
        "queue_drops": int(drops),
        "tracking": tracking,
        "control": steering,
        "resume": resumed,
        # The same numbers for every kind of sender (versus.py).
        "versus": versus(run_dir, meta, samples, idle_rtt, goodput_bps, queue) if idle else None,
        "bench_problems": problems,
    }


def table(summaries: list[dict]) -> str:
    """Markdown comparison table, one row per run."""
    head = ("| Scenario | Goodput (Mbit/s) | % of capacity | Added latency p50 | p95 | p99 | max "
            "| Probe loss | Retransmits | Peak queue |\n"
            "|---|---|---|---|---|---|---|---|---|---|\n")
    def ms(value: float) -> str:
        # Adding 0.0 turns a rounded "-0.0" (noise around the idle median) into "0.0".
        return f"{round(value, 1) + 0.0:.1f} ms"

    rows = []
    for s in summaries:
        a = s["added_latency_ms"]
        rows.append(
            f"| {s['description']} | {s['goodput_mbit']:.1f} | {s['goodput_pct_of_capacity']:.0f}% "
            f"| {ms(a['p50'])} | {ms(a['p95'])} | {ms(a['p99'])} | {ms(a['max'])} "
            f"| {s['probe_loss_pct']:.1f}% | {s['retransmits']} | {s['queue_peak_ms']:.0f} ms |"
        )
    return head + "\n".join(rows) + "\n"


def repeats_table(groups: list[tuple[str, list[dict]]]) -> str:
    """Markdown table pooling repeated runs of each scenario: medians, with
    the range across runs in brackets."""
    def spread(values: list[float]) -> str:
        # Adding 0.0 turns a rounded "-0.0" (noise around the idle median) into "0.0".
        values = sorted(round(v, 1) + 0.0 for v in values)
        text = f"{round(percentile(values, 50), 1) + 0.0:.1f} ms"
        return text if len(values) == 1 else f"{text} ({values[0]:.1f} to {values[-1]:.1f})"

    lines = ["| Scenario | Runs | Rate (% of cap) | Added latency p50 | p95 | p99 | Retransmits |",
             "|---|---|---|---|---|---|---|"]
    for label, runs in groups:
        of_cap = sorted(s["goodput_pct_of_cap"] for s in runs
                        if s.get("goodput_pct_of_cap") is not None)
        lines.append(
            f"| {label} | {len(runs)} "
            f"| {f'{percentile(of_cap, 50):.1f}%' if of_cap else 'n/a'} "
            f"| {spread([s['added_latency_ms']['p50'] for s in runs])} "
            f"| {spread([s['added_latency_ms']['p95'] for s in runs])} "
            f"| {spread([s['added_latency_ms']['p99'] for s in runs])} "
            f"| {sum(s['retransmits'] for s in runs)} |"
        )
    return "\n".join(lines) + "\n"
