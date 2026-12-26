"""Head to head: different ways of sending the same upload, judged alike.

netload's own analysis (control.py) reads netload's telemetry, which no other
sender has. Everything here comes from measurements that exist for every
sender and that the sender has no hand in:

* the independent probe flow, for the delay other traffic saw;
* the bottleneck queue's byte counter, for how fast the link was being used;
* the receiver's byte count, for goodput.

So an unthrottled upload, a fixed cap, another congestion control and netload
are all measured the same way. The one exception is a sender's share of the
link while a competing upload runs, which only the sender's own report can
give (the queue counter cannot tell two uploads apart).
"""

from __future__ import annotations

import json
from pathlib import Path

import numpy as np

from .control import MARK_GOODPUT_PCT, MARK_P95_MS, RECOVERED_SHARE, SETTLE_S
from .topology import Link
from .tracking import load_telemetry

# Other traffic "noticed" the upload while a probe waited longer than this.
NOTICED_MS = MARK_P95_MS
# The link's use is averaged over this long when looking for recovery.
RATE_WINDOW_S = 0.5

# Runs recorded before scenarios carried a sender and a condition.
LEGACY = {
    "nl-adapt-steady": ("netload", "steady"),
    "nl-adapt-halve": ("netload", "halve"),
    "nl-adapt-cross": ("netload", "cross"),
    "nl-adapt-cross-hold": ("netload-hold", "cross"),
    "nl-adapt-cross-yield": ("netload-yield", "cross"),
    "nl-adapt-route": ("netload", "route"),
    "nl-adapt-jitter20": ("netload", "jitter"),
    "nl-stress-loss1": ("netload", "loss"),
}

SENDERS = {  # display order and names
    "cubic": "Unthrottled upload (CUBIC)",
    "cap80": "Fixed cap at 80%",
    "bbr": "BBR",
    "vegas": "Vegas",
    "lp": "TCP-LP",
    "cdg": "CDG",
    "codel": "CUBIC, fq_codel router",
    "netload": "netload",
    "netload-bbr": "netload --cc bbr",
    "netload-hold": "netload --crowded hold",
    "netload-yield": "netload --crowded yield",
}
SHORT = {  # labels on charts
    "cubic": "CUBIC", "cap80": "cap 80%", "bbr": "BBR", "vegas": "Vegas", "lp": "TCP-LP",
    "cdg": "CDG", "codel": "fq_codel router", "netload": "netload", "netload-bbr": "netload + BBR",
    "netload-hold": "netload hold",
    "netload-yield": "netload yield",
}
CONDITIONS = {
    "steady": "Steady link",
    "halve": "Link halves for 20 s",
    "cross": "Competing upload for 20 s",
    "route": "Path 30 ms longer",
    "jitter": "20 ms jitter",
    "loss": "1% random loss",
}


def _pct(values: np.ndarray, q: float) -> float | None:
    return float(np.percentile(values, q)) if len(values) else None


def _link_use(queue: list[dict]) -> tuple[np.ndarray, np.ndarray]:
    """Bits per second leaving the bottleneck, averaged over RATE_WINDOW_S,
    at each queue sample."""
    times = np.array([q["time_s"] for q in queue])
    sent = np.array([q["sent_bytes"] for q in queue])
    back = np.searchsorted(times, times - RATE_WINDOW_S)
    span = times - times[back]
    rate = np.where(span > 0, (sent - sent[back]) * 8 / np.where(span > 0, span, 1), np.nan)
    return times, rate


def _recovery_s(queue: list[dict], mark: float, until: float, need_bps: float) -> float | None:
    """Seconds from `mark` until the link was again carrying `need_bps`.
    0.0 if it never fell below that within 10 s of the mark; None if it fell
    and had not come back by `until`."""
    times, rate = _link_use(queue)
    keep = (times >= mark) & (times <= until) & ~np.isnan(rate)
    times, rate = times[keep], rate[keep]
    low = np.flatnonzero((rate < need_bps) & (times <= mark + 10.0))
    if not len(low):
        return 0.0
    back = np.flatnonzero((rate >= need_bps) & (times > times[low[0]]))
    return None if not len(back) else float(times[back[0]] - mark)


def _own_share(run_dir: Path, meta: dict, start: float, end: float) -> float | None:
    """The sender's own delivered rate between `start` and `end`, as a share
    of the link, from its own report."""
    capacity = meta["payload_capacity_bps"]
    telemetry = run_dir / "telemetry.jsonl"
    if telemetry.is_file():
        got = [c["delivered_bps"] for c in load_telemetry(telemetry)["ctl"]
               if start <= c["t"] <= end and c.get("delivered_bps") is not None]
        return 100 * float(np.mean(got)) / capacity if got else None
    report = run_dir / "iperf3.json"
    if report.is_file():
        origin = meta["load_start"]
        got = [i["sum"]["bits_per_second"] for i in json.loads(report.read_text())["intervals"]
               if origin + i["sum"]["start"] >= start and origin + i["sum"]["end"] <= end]
        return 100 * float(np.mean(got)) / capacity if got else None
    return None


def versus(run_dir: Path, meta: dict, samples: list[tuple[float, float | None]],
           idle_rtt: float, goodput_bps: float, queue: list[dict]) -> dict | None:
    """One run's numbers for the head-to-head tables, or None if the run is
    not part of the comparison. `samples` has any path change already taken
    out (analyze.path_corrected)."""
    scn = meta["scenario"]
    sender, condition = scn.get("sender"), scn.get("condition")
    if not sender or not condition:
        sender, condition = LEGACY.get(scn["name"], (None, None))
    if not sender:
        return None

    link = Link(**scn["link"])
    capacity = meta["payload_capacity_bps"]
    load_start, load_end = meta["load_start"], meta["load_end"]
    events = meta.get("events") or {}
    slow = events.get("slow") if "end" in (events.get("slow") or {}) else None
    longer = events.get("longer") if "after" in (events.get("longer") or {}) else None
    cross = meta.get("cross")

    seen = [(sent, rtt - idle_rtt) for sent, rtt in samples
            if rtt is not None and load_start <= sent <= load_end]
    times = np.array([s for s, _ in seen])
    added = np.array([a for _, a in seen])
    # Judged like netload's own targets: not while a competing upload runs
    # (that delay is the competitor's), nor just after the link slows down.
    judged = np.ones(len(seen), dtype=bool)
    if slow:
        judged &= ~((times >= slow["start"]) & (times <= slow["start"] + SETTLE_S))
    if cross:
        judged &= ~((times >= cross["start"]) & (times <= cross["end"] + SETTLE_S))
    interval_s = scn.get("probe_interval_ms", 20) / 1000

    duration = load_end - load_start
    available = capacity * duration
    if slow:
        overlap = max(0.0, min(slow["end"], load_end) - max(slow["start"], load_start))
        available -= (capacity - slow["payload_capacity_bps"]) * overlap

    mark = slow["end"] if slow else cross["end"] if cross else longer["after"] if longer else None
    recovery = None
    if mark is not None and mark < load_end:
        recovery = _recovery_s(queue, mark, load_end, RECOVERED_SHARE * link.rate_bps)

    during = None
    if cross:
        inside = (times >= cross["start"] + SETTLE_S) & (times <= cross["end"])
        during = {"share_pct": _own_share(run_dir, meta, cross["start"] + SETTLE_S, cross["end"]),
                  "added_p50_ms": _pct(added[inside], 50)}

    return {
        "sender": sender,
        "condition": condition,
        "goodput_pct": 100 * goodput_bps * duration / available,
        "added_p50_ms": _pct(added[judged], 50),
        "added_p95_ms": _pct(added[judged], 95),
        "added_p99_ms": _pct(added[judged], 99),
        # Seconds in which other traffic waited more than NOTICED_MS, per
        # minute of upload (judged time only).
        "noticed_s_per_min": (60 * float(np.sum(added[judged] > NOTICED_MS)) * interval_s
                              / max(float(np.sum(judged)) * interval_s, 1e-9)),
        "recovered": None if mark is None or mark >= load_end else recovery is not None,
        "recovery_s": recovery,
        "during_cross": during,
    }


def _spread(values: list[float | None], unit: str, digits: int = 1) -> str:
    values = [v for v in values if v is not None]
    if not values:
        return "n/a"
    middle = float(np.median(values))
    if len(values) == 1 or max(values) - min(values) < 10 ** -digits:
        return f"{middle:.{digits}f}{unit}"
    return f"{middle:.{digits}f}{unit} ({min(values):.{digits}f} to {max(values):.{digits}f})"


def matrix(groups: list[tuple[str, list[dict]]]) -> dict[tuple[str, str], list[dict]]:
    """Every clean run's versus numbers, by (sender, condition)."""
    cells: dict[tuple[str, str], list[dict]] = {}
    for _, runs in groups:
        for run in runs:
            v = run.get("versus")
            if v:
                cells.setdefault((v["sender"], v["condition"]), []).append(v)
    return cells


def _recovery(vs: list[dict]) -> str:
    if not any(v["recovered"] is not None for v in vs):
        return "n/a"
    never = sum(1 for v in vs if v["recovered"] is False)
    text = _spread([v["recovery_s"] for v in vs], " s")
    if never:
        return f"never ({never} of {len(vs)})" + ("" if text == "n/a" else f"; else {text}")
    return text


def versus_table(groups: list[tuple[str, list[dict]]]) -> str:
    """Markdown: one table per measure, senders down, conditions across."""
    cells = matrix(groups)
    if not cells:
        return ""
    senders = [s for s in SENDERS if any(k[0] == s for k in cells)]
    conditions = [c for c in CONDITIONS if any(k[1] == c for k in cells)]

    def grid(title: str, cell) -> list[str]:
        lines = ["", title, "", "| Sender | " + " | ".join(CONDITIONS[c] for c in conditions) + " |",
                 "|---|" + "---|" * len(conditions)]
        for s in senders:
            row = [cell(cells[(s, c)]) if (s, c) in cells else "" for c in conditions]
            lines.append(f"| {SENDERS[s]} | " + " | ".join(row) + " |")
        return lines

    out = ["", "Head to head (medians; range across clean runs in brackets):"]
    out += grid("Goodput, % of what the link could carry:",
                lambda vs: _spread([v["goodput_pct"] for v in vs], "%"))
    out += grid("Added delay for other traffic, p95:",
                lambda vs: _spread([v["added_p95_ms"] for v in vs], " ms"))
    out += grid(f"Seconds per minute in which other traffic waited over {NOTICED_MS:g} ms:",
                lambda vs: _spread([v["noticed_s_per_min"] for v in vs], " s"))
    out += grid(f"Seconds until the link is {100 * RECOVERED_SHARE:g}% used again after the disturbance:",
                _recovery)
    crowd = {k: [v["during_cross"] for v in vs if v.get("during_cross")] for k, vs in cells.items()}
    crowd = {k: ds for k, ds in crowd.items() if ds}
    if crowd:
        out += ["", "While the competing upload ran:", "",
                "| Sender | Own share of the link | Delay other traffic saw, median |", "|---|---|---|"]
        for s in senders:
            for (sender, _), ds in crowd.items():
                if sender == s:
                    out.append(f"| {SENDERS[s]} | {_spread([d['share_pct'] for d in ds], '%')} "
                               f"| {_spread([d['added_p50_ms'] for d in ds], ' ms')} |")
    runs = sorted({len(vs) for vs in cells.values()})
    out += ["", f"Runs per cell: {runs[0]}" + ("" if len(runs) == 1 else f" to {runs[-1]}") + ". "
            f"Delay comes from an independent probe flow and leaves out the time a competing upload "
            f"ran and the {SETTLE_S:g} s after it, and the {SETTLE_S:g} s after the link slowed. "
            f"Recovery is read from the bottleneck's own byte counter. netload's targets for "
            f"reference: goodput ≥ {MARK_GOODPUT_PCT:g}%, delay p95 ≤ {MARK_P95_MS:g} ms."]
    return "\n".join(out) + "\n"
