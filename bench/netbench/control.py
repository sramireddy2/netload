"""Judge an adaptive transfer: did netload use the link while keeping the
delay it adds for other traffic small?

The judge is the independent probe flow (irtt.json), never netload's own
estimate: `added delay` below is the probe's round trip minus its idle value.
What netload decided along the way comes from its telemetry (the "ctl"
records, one per 20 ms): the rate it allowed itself, and each cut.
"""

from __future__ import annotations

from pathlib import Path

import numpy as np

from .tracking import load_telemetry

# Targets agreed before the first run (PLAN.md, M4): over a whole 60 s
# transfer on a clean link, startup included. A scenario may set its own,
# tighter or looser (runner.py: goodput_limit_pct, p95_limit_ms).
MARK_GOODPUT_PCT = 80.0
MARK_P95_MS = 30.0
# The first seconds are judged separately as well: the opening ramp overshoots
# once by design, and the steady behaviour should not hide behind it or be
# hidden by it.
STARTUP_S = 10.0
# M5: after a disturbance ends, netload has "recovered" once it is sending at
# this share of what the link can carry. How long that may take is set per
# scenario (runner.py, recovery_limit_s).
RECOVERED_SHARE = 0.8
# Delay is not judged for this long after the link slows down (the queue that
# was sized for the faster link has to drain first), nor for this long after a
# competing upload stops.
SETTLE_S = 2.0
# Two netload transfers on one link (targets set after the head-to-head
# benchmark): the one that starts second must get this share of the link in
# its first PAIR_EARLY_S seconds, and this share from PAIR_LATE_S seconds on.
MARK_SHARE_EARLY_PCT = 25.0
MARK_SHARE_LATE_PCT = 35.0
PAIR_EARLY_S = 30.0
PAIR_LATE_S = 90.0
# Delay with both running is reported from this long after the second starts.
PAIR_SETTLED_S = 10.0

CUTS = {"cut_delay": "delay", "cut_loss": "loss", "backoff": "no signal"}


def _pct(values: np.ndarray, q: float) -> float | None:
    return float(np.percentile(values, q)) if len(values) else None


def _recovery_s(ctl: list[dict], mark: float, capacity: float) -> float | None:
    """Seconds from `mark` until netload was sending at RECOVERED_SHARE of
    `capacity` again. 0.0 if it never dropped below that within 10 s of the
    mark; None if it dropped and did not come back before the transfer ended.

    "Sending" is the rate measured on the connection (telemetry's sent_bps,
    an average over about 200 ms), not the rate netload allowed itself."""
    need = RECOVERED_SHARE * capacity
    rates = [(c["t"], c["sent_bps"]) for c in ctl if c["t"] >= mark and c.get("sent_bps") is not None]
    dip = next((t for t, r in rates if r < need and t <= mark + 10.0), None)
    if dip is None:
        return 0.0
    back = next((t for t, r in rates if t > dip and r >= need), None)
    return None if back is None else back - mark


def control(run_dir: Path, meta: dict, samples: list[tuple[float, float | None]],
            idle_rtt: float, goodput_bps: float) -> dict | None:
    """Summary of one adaptive run, or None if netload did not adapt in it."""
    path = run_dir / "telemetry.jsonl"
    if not path.is_file():
        return None
    tel = load_telemetry(path)
    if tel["header"] is None or not tel["header"]["config"].get("adaptive") or not tel["ctl"]:
        return None

    scn = meta["scenario"]
    capacity = meta["payload_capacity_bps"]
    load_start, load_end = meta["load_start"], meta["load_end"]
    ctl = tel["ctl"]
    t0 = ctl[0]["t"]  # the moment netload began steering
    problems = []

    # What was done to the link mid-run, and so what is judged when.
    events = meta.get("events") or {}
    slow, longer, cross = events.get("slow"), events.get("longer"), meta.get("cross")
    for name, event, keys in (("link slowdown", slow, ("start", "end")),
                              ("path change", longer, ("before", "after"))):
        if event is not None and not all(k in event for k in keys):
            problems.append(f"the transfer ended before the {name} was complete")
    if cross is not None and cross["end"] > load_end:
        problems.append("the transfer ended before the competing upload did")
    slow = slow if slow and "end" in slow else None
    longer = longer if longer and "after" in longer else None

    # The probe's added delay. `samples` already has any path change taken
    # out (analyze.path_corrected).
    skipped = []  # (from, until) stretches left out of the delay verdict
    if slow:
        skipped.append((slow["start"], slow["start"] + SETTLE_S))
    if cross:
        skipped.append((cross["start"], cross["end"] + SETTLE_S))
    truth = [(sent, rtt - idle_rtt) for sent, rtt in samples
             if rtt is not None and load_start <= sent <= load_end]
    all_times = np.array([s for s, _ in truth])
    all_added = np.array([a for _, a in truth])
    judged = np.ones(len(truth), dtype=bool)
    for start, end in skipped:
        judged &= ~((all_times >= start) & (all_times <= end))
    times, added = all_times[judged], all_added[judged]
    early, late = added[times < t0 + STARTUP_S], added[times >= t0 + STARTUP_S]

    cut_events = [(c["t"], c["event"]) for c in ctl if c.get("event") in CUTS]
    counts = {name: sum(1 for _, e in cut_events if e == key) for key, name in CUTS.items()}
    steady = next((c["t"] for c in ctl if c["state"] != "startup"), None)
    rates = np.array([c["rate_bps"] for c in ctl], dtype=float)
    rate_t = np.array([c["t"] for c in ctl])
    after = rates[rate_t >= t0 + STARTUP_S]
    signals = {c["signal"] for c in ctl if c.get("signal")}

    gates = list(scn.get("gates") or [])
    gate = scn.get("measure") == "adapt" and bool(gates)
    if tel["end"] is None:
        problems.append("telemetry file is incomplete (no end record)")
    # A transfer much slower than expected runs on after the latency probe
    # has stopped. Where targets must be met that makes the run unusable;
    # elsewhere the part that was seen is reported, and the gap noted.
    unjudged_s = max(0.0, load_end - all_times[-1]) if len(all_times) else 0.0
    if unjudged_s < 1.0:
        unjudged_s = 0.0
    elif gate:
        problems.append("the transfer outlasted the latency probe; its last "
                        f"{unjudged_s:.0f} s were not judged")

    # Goodput against what the link could carry while the transfer ran: less,
    # for as long as the link was slowed down.
    duration = load_end - load_start
    available = capacity * duration
    if slow:
        overlap = max(0.0, min(slow["end"], load_end) - max(slow["start"], load_start))
        available -= (capacity - slow["payload_capacity_bps"]) * overlap
    goodput_pct = 100 * goodput_bps * duration / available

    # Recovery: from the end of the disturbance (for a path change, from the
    # change itself: nothing else ends).
    mark = slow["end"] if slow else cross["end"] if cross else longer["after"] if longer else None
    recovery_s = None if mark is None else _recovery_s(ctl, mark, capacity)
    limit = scn.get("recovery_limit_s")

    during = None
    if cross:
        inside = (all_times >= cross["start"] + SETTLE_S) & (all_times <= cross["end"])
        got = [c["delivered_bps"] for c in ctl
               if cross["start"] + SETTLE_S <= c["t"] <= cross["end"] and c.get("delivered_bps") is not None]
        during = {"added_p50_ms": _pct(all_added[inside], 50), "added_p95_ms": _pct(all_added[inside], 95),
                  "share_pct": 100 * float(np.mean(got)) / capacity if got else None}

    # A second netload transfer beside this one: how the two shared the
    # link, and what other traffic saw while both ran.
    pair, both = None, meta.get("second")
    second_file = run_dir / "telemetry2.jsonl"
    if both and "end" in both and second_file.is_file():
        start, end = both["start"] + SETTLE_S, min(both["end"], load_end)

        def got(records: list[dict]) -> float | None:
            rates = [c["delivered_bps"] for c in records
                     if start <= c["t"] <= end and c.get("delivered_bps") is not None]
            return 100 * float(np.mean(rates)) / capacity if rates else None
        inside = (all_times >= start) & (all_times <= end)
        newcomer = load_telemetry(second_file)["ctl"]

        def share(records: list[dict], a: float, b: float) -> float | None:
            """Share of the link delivered between a and b seconds after the
            second transfer started, while both ran; None if under 10 s of it."""
            lo, hi = both["start"] + a, min(both["start"] + b, end)
            rates = [c["delivered_bps"] for c in records
                     if lo <= c["t"] <= hi and c.get("delivered_bps") is not None]
            return 100 * float(np.mean(rates)) / capacity if rates and hi - lo >= 10.0 else None
        inside = (all_times >= start) & (all_times <= end)
        settled = (all_times >= both["start"] + PAIR_SETTLED_S) & (all_times <= end)
        pair = {"seconds": max(0.0, end - start), "first_share_pct": got(ctl),
                "second_share_pct": got(newcomer),
                "second_first_30s_pct": share(newcomer, 0.0, PAIR_EARLY_S),
                "second_late_pct": share(newcomer, PAIR_LATE_S, float("inf")),
                "first_late_pct": share(ctl, PAIR_LATE_S, float("inf")),
                "added_p50_ms": _pct(all_added[inside], 50),
                "added_p95_ms": _pct(all_added[inside], 95),
                "settled_p95_ms": _pct(all_added[settled], 95)}

    p95 = _pct(added, 95)
    goodput_limit = scn.get("goodput_limit_pct") or MARK_GOODPUT_PCT
    p95_limit = scn.get("p95_limit_ms") or MARK_P95_MS
    marks = {"goodput": goodput_pct >= goodput_limit,
             "p95": p95 is not None and p95 <= p95_limit}
    if pair:
        soon, later = pair["second_first_30s_pct"], pair["second_late_pct"]
        marks["share"] = (soon is not None and soon >= MARK_SHARE_EARLY_PCT
                          and later is not None and later >= MARK_SHARE_LATE_PCT)
    if mark is not None and limit is not None:
        marks["recovery"] = recovery_s is not None and recovery_s <= limit

    return {
        "gate": gate,
        "gates": gates,
        "goodput_limit_pct": goodput_limit,
        "p95_limit_ms": p95_limit,
        "budget_ms": tel["header"]["config"].get("budget_ms"),
        "crowded": tel["header"]["config"].get("crowded"),
        "goodput_pct": goodput_pct,
        "added_p50_ms": _pct(added, 50),
        "added_p95_ms": p95,
        "added_p99_ms": _pct(added, 99),
        "added_max_ms": float(added.max()) if len(added) else None,
        # Seconds of the transfer left out of the delay figures above (while a
        # competing upload ran, or just after the link slowed).
        "delay_skipped_s": sum(min(end, load_end) - max(start, load_start) for start, end in skipped
                               if min(end, load_end) > max(start, load_start)),
        # The opening ramp: how long until the first cut, and the worst delay
        # anyone saw in the first seconds.
        "startup_s": None if steady is None else steady - t0,
        "startup_spike_ms": float(early.max()) if len(early) else None,
        # Everything after it.
        "steady_p95_ms": _pct(late, 95),
        "steady_p99_ms": _pct(late, 99),
        "steady_max_ms": float(late.max()) if len(late) else None,
        "steady_rate_pct": 100 * float(after.mean()) / capacity if len(after) else None,
        "peak_rate_pct": 100 * float(rates.max()) / capacity,
        "cuts": counts,
        "cuts_per_min": 60 * len(cut_events) / max(ctl[-1]["t"] - t0, 1e-9),
        "rebases": sum(1 for c in ctl if c.get("event") == "rebase"),
        "held_pct": 100 * sum(1 for c in ctl if c["state"] == "holding") / len(ctl),
        "limited_pct": 100 * sum(1 for c in ctl if c.get("limited")) / len(ctl),
        "frozen_pct": 100 * sum(1 for c in ctl if c.get("frozen")) / len(ctl),
        "signal": "+".join(sorted(signals)) or None,
        "transfer_s": duration,
        "unjudged_s": unjudged_s,
        "recovery_s": recovery_s,
        "recovery_limit_s": limit if mark is not None else None,
        "recovered": None if mark is None else recovery_s is not None,
        "during_cross": during,
        "pair": pair,
        "marks": marks,
        "problems": problems,
    }


def _mark(ok: bool) -> str:
    return " ✓" if ok else " ✗"


def _spread(values: list[float | None], unit: str, digits: int = 1) -> str:
    """Median, with the range in brackets when there are several runs."""
    values = sorted(v for v in values if v is not None)
    if not values:
        return "n/a"
    median = float(np.median(values))
    if len(values) == 1:
        return f"{median:.{digits}f}{unit}"
    return f"{median:.{digits}f}{unit} ({values[0]:.{digits}f} to {values[-1]:.{digits}f})"


def _recovery(cs: list[dict]) -> str:
    """How long recovery took: a median with its range, counting a run that
    never recovered as worse than any that did."""
    if not any(c.get("recovered") is not None for c in cs):
        return "n/a"
    never = sum(1 for c in cs if c.get("recovered") is False)
    text = _spread([c["recovery_s"] for c in cs], " s")
    if never:
        text = f"never in {never} of {len(cs)}" + ("" if text == "n/a" else f"; else {text}")
    if len(cs) == 1 and "recovery" in cs[0]["marks"]:
        text += _mark(cs[0]["marks"]["recovery"])
    return text


def control_table(groups: list[tuple[str, list[dict]]]) -> str:
    """Markdown table of the adaptive runs, one row per scenario; several runs
    are pooled as a median with the range in brackets."""
    lines = [
        "| Scenario | Runs | Goodput (% of link) | Added delay p50 | p95 | p99 "
        "| Back at 80% after | Startup: first cut after | Startup: worst delay | After startup: p95 | max "
        "| Cuts per minute | Cuts (delay / loss / no signal) | Path re-measured |",
        "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|",
    ]
    for label, runs in groups:
        cs = [s["control"] for s in runs if s.get("control")]
        if not cs:
            continue
        col = lambda key, unit=" ms", digits=1: _spread([c[key] for c in cs], unit, digits)  # noqa: E731
        single = len(cs) == 1
        cuts = " / ".join(str(sum(c["cuts"][name] for c in cs)) for name in CUTS.values())
        lines.append(
            f"| {label} | {len(cs)} "
            f"| {col('goodput_pct', '%')}{_mark(cs[0]['marks']['goodput']) if single else ''} "
            f"| {col('added_p50_ms')} "
            f"| {col('added_p95_ms')}{_mark(cs[0]['marks']['p95']) if single else ''} "
            f"| {col('added_p99_ms')} | {_recovery(cs)} | {col('startup_s', ' s')} "
            f"| {col('startup_spike_ms')} "
            f"| {col('steady_p95_ms')} | {col('steady_max_ms')} "
            f"| {col('cuts_per_min', '', 0)} | {cuts} | {sum(c.get('rebases', 0) for c in cs)} |"
        )
    lines.append("")
    lines.append(
        f"Targets: goodput ≥ {MARK_GOODPUT_PCT:g}% of what the link could carry during the "
        f"transfer, and added delay p95 ≤ {MARK_P95_MS:g} ms, both over the whole transfer "
        f"including its startup, unless the scenario sets its own (the steady 20 Mbit/s link: "
        f"p95 ≤ 15 ms; 1% random loss: goodput ≥ 35%). Added delay is measured by an independent probe flow; it leaves "
        f"out the time a competing upload ran and the {SETTLE_S:g} s after it, and the "
        f"{SETTLE_S:g} s after the link slowed down. \"Back at {100 * RECOVERED_SHARE:g}%\" is how "
        f"long after the disturbance ended netload was sending at {100 * RECOVERED_SHARE:g}% of the "
        f"link again (after a path change: how long after the change). Startup is the first "
        f"{STARTUP_S:g} s. Which targets count for a scenario is in the verdicts below."
    )
    crowded = [(label, [s["control"]["during_cross"] for s in runs
                        if s.get("control") and s["control"].get("during_cross")])
               for label, runs in groups]
    crowded = [(label, ds) for label, ds in crowded if ds]
    if crowded:
        lines += ["", "While the competing upload ran:", "",
                  "| Scenario | Runs | netload's share of the link | Delay p50 | p95 |",
                  "|---|---|---|---|---|"]
        for label, ds in crowded:
            lines.append(f"| {label} | {len(ds)} | {_spread([d['share_pct'] for d in ds], '%')} "
                         f"| {_spread([d['added_p50_ms'] for d in ds], ' ms')} "
                         f"| {_spread([d['added_p95_ms'] for d in ds], ' ms')} |")
    for label, runs in groups:
        pairs = [s["control"]["pair"] for s in runs if s.get("control") and s["control"].get("pair")]
        if pairs:
            timed = [p for p in pairs if p.get("second_late_pct") is not None]
            over_time = ("" if not timed else
                         f" The second had {_spread([p['second_first_30s_pct'] for p in timed], '%')} "
                         f"in its first {PAIR_EARLY_S:g} s and "
                         f"{_spread([p['second_late_pct'] for p in timed], '%')} from {PAIR_LATE_S:g} s "
                         f"on (the first then {_spread([p['first_late_pct'] for p in timed], '%')}); "
                         f"delay p95 from {PAIR_SETTLED_S:g} s after it joined: "
                         f"{_spread([p['settled_p95_ms'] for p in timed], ' ms')}.")
            lines += ["", f"{label}, while both ran ({_spread([p['seconds'] for p in pairs], ' s')}): "
                      f"the first had {_spread([p['first_share_pct'] for p in pairs], '%')} of the "
                      f"link and the second {_spread([p['second_share_pct'] for p in pairs], '%')}; "
                      f"other traffic saw {_spread([p['added_p95_ms'] for p in pairs], ' ms')} of "
                      f"added delay at p95."]
    return "\n".join(lines) + "\n"


def _gate_text(gate: str, c: dict) -> str:
    return {
        "goodput": f"goodput ≥ {c.get('goodput_limit_pct') or MARK_GOODPUT_PCT:g}%",
        "p95": f"added delay p95 ≤ {c.get('p95_limit_ms') or MARK_P95_MS:g} ms",
        "share": f"the second transfer gets ≥ {MARK_SHARE_EARLY_PCT:g}% of the link in its first "
                 f"{PAIR_EARLY_S:g} s and ≥ {MARK_SHARE_LATE_PCT:g}% from {PAIR_LATE_S:g} s on",
        "recovery": f"back at {100 * RECOVERED_SHARE:g}% within {c.get('recovery_limit_s') or 0:g} s",
    }[gate]


def control_verdicts(groups: list[tuple[str, list[dict]]]) -> list[str]:
    """One line per scenario: in how many runs its targets were met."""
    out = []
    for label, runs in groups:
        cs = [s["control"] for s in runs if s.get("control")]
        if not cs:
            continue
        gates = cs[0].get("gates") or []
        if cs[0]["gate"]:
            wanted = [_gate_text(g, cs[0]) for g in gates]
            met = sum(1 for c in cs if all(c["marks"].get(g, False) for g in gates))
            each = ", ".join(f"{g} in {sum(1 for c in cs if c['marks'].get(g, False))}" for g in gates)
            line = (f"{label} (gate: {'; '.join(wanted)}): met in {met} of {len(cs)} run(s)"
                    + (f" ({each})" if len(gates) > 1 else ""))
        else:
            each = ", ".join(f"{g} met in {sum(1 for c in cs if c['marks'].get(g, False))}"
                             for g in cs[0]["marks"])
            line = f"{label} (for information, {len(cs)} run(s)): {each}"
        unjudged = [c["unjudged_s"] for c in cs if c.get("unjudged_s")]
        if unjudged:
            line += (f"; the transfer outlasted the latency probe, so the last "
                     f"{min(unjudged):.0f} to {max(unjudged):.0f} s of delay were not measured")
        out.append(line)
    return out
