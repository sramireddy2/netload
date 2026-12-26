"""Does netload's own delay estimate follow what really happened?

netload estimates the delay being added on its path from two signals: the data
connection's round-trip time ("tcp") and its own echo probes ("probe"). Both
end up in telemetry.jsonl. The referee is the bench's irtt probe flow, which
netload knows nothing about.

Definitions:

* truth at time t     - how much longer than the idle round trip an irtt probe
                        sent at t took. That is the delay a packet sent at t
                        experienced.
* estimate at time t  - what netload believed at t.
* error               - estimate minus truth, compared in 100 ms bins (the
                        median of each within the bin) over the load phase.
* lag                 - how far the estimate has to be shifted back in time to
                        fit the truth best. An estimate built from round trips
                        can never have a lag of zero: a packet that waits
                        150 ms in a queue reports that wait 150 ms after it was
                        sent.

* detection delay     - how long after the truth first crosses the latency
                        budget (15 ms of added delay) the estimate crosses it
                        too. This is what a controller cares about: how late
                        it learns that a queue has started to build.

Both clocks are the machine's monotonic clock, so no alignment is needed
beyond the header's start time.
"""

from __future__ import annotations

import json
from pathlib import Path

import numpy as np

BIN_S = 0.1
GRID_S = 0.02
SIGNALS = ("tcp", "probe")

# Pass marks agreed before the first measurement (PLAN.md, M3).
MARK_MEDIAN_ERROR_MS = 5.0
MARK_P95_ERROR_MS = 25.0
MARK_LAG_MS = 200.0
MARK_CONTROL_P95_MS = 3.0
# Lag is found by sliding the estimate along the truth. That needs the truth
# to move: below this spread (5th to 95th percentile) there is nothing to
# line up, and no lag is reported.
MIN_SPREAD_FOR_LAG_MS = 5.0
# The latency budget in PLAN.md: the level at which netload must react.
DETECT_THRESHOLD_MS = 15.0


def first_crossing(times: np.ndarray, values: np.ndarray, threshold: float,
                   run: int, after: float = float("-inf")) -> float | None:
    """Time of the first of `run` consecutive samples at or above `threshold`,
    looking only at samples from `after` on; None if there is none."""
    streak = 0
    for i in range(len(times)):
        if times[i] < after or values[i] < threshold:
            streak = 0
            continue
        streak += 1
        if streak == run:
            return float(times[i - run + 1])
    return None


def detection_delay_ms(truth_t: np.ndarray, truth_v: np.ndarray,
                       est_t: np.ndarray, est_v: np.ndarray) -> float | None:
    """Time from the truth first crossing the budget to the estimate crossing
    it. Three consecutive probes must agree before the truth counts as having
    crossed, so one stalled probe does not start the clock. None if the truth
    never crosses, or the estimate never follows."""
    crossed = first_crossing(truth_t, truth_v, DETECT_THRESHOLD_MS, run=3)
    if crossed is None:
        return None
    # An estimate already above the budget a moment earlier counts as a
    # (slightly) negative delay; anything older is a different event.
    seen = first_crossing(est_t, est_v, DETECT_THRESHOLD_MS, run=2, after=crossed - 0.5)
    return None if seen is None else (seen - crossed) * 1e3


# netload's echo probes and the independent probe flow cross the same link, so
# they see the same queue. If one of netload's probes takes this much longer
# than anything the independent flow saw around the same time, the delay was
# not on the link: the machine froze one of netload's processes (seen on a
# busy WSL2 host: the receiver stopped for 0.5 s, then answered ten probes at
# once). Such a run says nothing about netload.
PROCESS_STALL_LIMIT_MS = 100.0


def process_stall_ms(tel: dict, samples: list[tuple[float, float | None]]) -> float:
    """The most by which one of netload's own probes outlasted every
    independent probe sent while it was in flight (plus 100 ms either side)."""
    times = np.array([s for s, _ in samples])
    # A lost independent probe may have met any delay at all.
    rtts = np.array([np.inf if r is None else r for _, r in samples])
    worst = 0.0
    for rec in tel["probe"]:
        if rec.get("lost") or rec.get("rtt_us") is None:
            continue
        rtt_ms = rec["rtt_us"] / 1e3
        if rtt_ms <= PROCESS_STALL_LIMIT_MS:
            continue
        lo = np.searchsorted(times, rec["t"] - rtt_ms / 1e3 - 0.1)
        hi = np.searchsorted(times, rec["t"] + 0.1)
        if hi > lo:
            worst = max(worst, rtt_ms - float(rtts[lo:hi].max()))
    return worst


def load_telemetry(path: Path) -> dict:
    """telemetry.jsonl as lists of records by type, with times converted to
    seconds on the machine's monotonic clock."""
    out: dict = {"header": None, "tcp": [], "probe": [], "est": [], "ctl": [], "end": None}
    with open(path) as f:
        for line in f:
            rec = json.loads(line)
            kind = rec["type"]
            if kind == "header":
                out["header"] = rec
                continue
            rec["t"] = (out["header"]["start_mono_ns"] + rec["t_ns"]) / 1e9
            if kind == "end":
                out["end"] = rec
            elif kind in out:
                out[kind].append(rec)
    return out


def estimate_series(tel: dict, signal: str) -> tuple[np.ndarray, np.ndarray]:
    """(times, added delay in ms) for the moments `signal` had an estimate."""
    points = [(e["t"], e[signal]["added_us"] / 1e3) for e in tel["est"]
              if e[signal]["added_us"] is not None]
    if not points:
        return np.array([]), np.array([])
    times, values = zip(*points)
    return np.array(times), np.array(values)


def truth_series(samples: list[tuple[float, float | None]], idle_rtt: float,
                 start: float, end: float) -> tuple[np.ndarray, np.ndarray]:
    points = [(s, r - idle_rtt) for s, r in samples if r is not None and start <= s <= end]
    if not points:
        return np.array([]), np.array([])
    times, values = zip(*points)
    return np.array(times), np.array(values)


def binned_median(times: np.ndarray, values: np.ndarray, edges: np.ndarray) -> np.ndarray:
    """Median of `values` in each bin; NaN where a bin is empty."""
    out = np.full(len(edges) - 1, np.nan)
    if len(times) == 0:
        return out
    index = np.digitize(times, edges) - 1
    for i in range(len(out)):
        inside = values[index == i]
        if len(inside):
            out[i] = np.median(inside)
    return out


def best_lag(truth_t: np.ndarray, truth_v: np.ndarray, est_t: np.ndarray, est_v: np.ndarray,
             start: float, end: float) -> tuple[float, float]:
    """(lag in ms, median error in ms at that lag). A positive lag means the
    estimate shows what the truth showed that much earlier."""
    grid = np.arange(start, end, GRID_S)
    truth = np.interp(grid, truth_t, truth_v)
    best = (0.0, float("inf"), float("inf"))
    for shift in np.arange(-0.2, 0.8 + 1e-9, GRID_S):
        error = np.abs(np.interp(grid + shift, est_t, est_v) - truth)
        mean = float(np.mean(error))
        if mean < best[1]:
            best = (float(shift), mean, float(np.median(error)))
    return best[0] * 1e3, best[2]


def track(run_dir: Path, meta: dict, samples: list[tuple[float, float | None]],
          idle_rtt: float) -> dict | None:
    """Compare netload's estimates with the probe flow for one run, or None if
    the run has no telemetry."""
    path = run_dir / "telemetry.jsonl"
    if not path.is_file():
        return None
    tel = load_telemetry(path)
    if tel["header"] is None or not tel["est"]:
        return {"problems": ["telemetry file has no estimates"], "signals": {}}

    # Judge the stretch during which netload was measuring.
    start = max(meta["load_start"], tel["est"][0]["t"])
    end = min(meta["load_end"], tel["est"][-1]["t"])
    truth_t, truth_v = truth_series(samples, idle_rtt, start, end)
    edges = np.arange(start, end + BIN_S, BIN_S)
    truth_bins = binned_median(truth_t, truth_v, edges)
    role = meta["scenario"].get("measure")

    problems = []
    if tel["end"] is None:
        problems.append("telemetry file is incomplete (no end record)")
    if len(truth_t) < 10:
        problems.append("too few probe samples to judge the estimate")
    if tel["header"]["config"]["probing"] and tel["end"] and tel["end"]["probes_received"] == 0:
        problems.append("none of netload's echo probes were answered")
    stall_ms = process_stall_ms(tel, samples)
    if stall_ms > PROCESS_STALL_LIMIT_MS:
        problems.append(f"machine froze one of netload's processes: one of its probes took "
                        f"{stall_ms:.0f} ms longer than anything the independent probe saw "
                        f"(limit {PROCESS_STALL_LIMIT_MS:g} ms)")

    signals: dict = {}
    for signal in SIGNALS:
        est_t, est_v = estimate_series(tel, signal)
        if len(est_t) < 10 or len(truth_t) < 10:
            signals[signal] = None
            continue
        est_bins = binned_median(est_t, est_v, edges)
        both = ~np.isnan(truth_bins) & ~np.isnan(est_bins)
        error = est_bins[both] - truth_bins[both]
        lag_ms = lag_error = None
        if np.percentile(truth_v, 95) - np.percentile(truth_v, 5) >= MIN_SPREAD_FOR_LAG_MS:
            lag_ms, lag_error = best_lag(truth_t, truth_v, est_t, est_v, start, end)
        result = {
            "bins": int(both.sum()),
            # Share of the time the truth was known that an estimate existed.
            "coverage_pct": 100 * float(both.sum()) / max(1, int((~np.isnan(truth_bins)).sum())),
            "median_error_ms": float(np.median(np.abs(error))),
            "p95_error_ms": float(np.percentile(np.abs(error), 95)),
            # Signed: positive means the estimate reads high.
            "bias_ms": float(np.median(error)),
            "lag_ms": lag_ms,
            "median_error_at_best_lag_ms": lag_error,
            "detection_delay_ms": detection_delay_ms(truth_t, truth_v, est_t, est_v),
            "estimate_p50_ms": float(np.percentile(est_v, 50)),
            "estimate_p95_ms": float(np.percentile(est_v, 95)),
            "baseline_ms": next((e[signal]["baseline_us"] / 1e3 for e in reversed(tel["est"])
                                 if e[signal]["baseline_us"] is not None), None),
        }
        if role == "control":
            result["marks"] = {"control_p95": result["estimate_p95_ms"] <= MARK_CONTROL_P95_MS}
        elif role == "tracking":
            result["marks"] = {
                "median_error": result["median_error_ms"] <= MARK_MEDIAN_ERROR_MS,
                "p95_error": result["p95_error_ms"] <= MARK_P95_ERROR_MS,
            }
            if lag_ms is not None:
                result["marks"]["lag"] = abs(lag_ms) <= MARK_LAG_MS
        signals[signal] = result

    return {
        "role": role,
        "truth_p50_ms": float(np.percentile(truth_v, 50)) if len(truth_v) else None,
        "truth_p95_ms": float(np.percentile(truth_v, 95)) if len(truth_v) else None,
        "probes": None if tel["end"] is None else {
            k: tel["end"][f"probes_{k}"] for k in ("sent", "received", "lost")},
        "process_stall_ms": stall_ms,
        "signals": signals,
        "problems": problems,
    }


def _mark(result: dict, key: str) -> str:
    marks = result.get("marks") or {}
    if key not in marks:
        return ""
    return " ✓" if marks[key] else " ✗"


def _pooled(values: list[float | None], unit: str = " ms") -> str:
    """Median, with the range in brackets when there are several runs."""
    values = sorted(v for v in values if v is not None)
    if not values:
        return "n/a"
    median = float(np.median(values))
    if len(values) == 1:
        return f"{median:.1f}{unit}"
    return f"{median:.1f}{unit} ({values[0]:.1f} to {values[-1]:.1f})"


def tracking_table(groups: list[tuple[str, list[dict]]]) -> str:
    """Markdown table of estimate-versus-truth, one row per scenario and
    signal. `groups` is (label, summaries of that scenario's runs); several
    runs are pooled as a median with the range in brackets. A tick or cross
    marks the single-run results against the pass marks."""
    lines = [
        "| Scenario | Signal | Runs | True added delay p50 / p95 | Estimate p50 / p95 "
        "| Median error | Error p95 | Lag | Error with lag removed | Detection delay |",
        "|---|---|---|---|---|---|---|---|---|---|",
    ]
    names = {"tcp": "TCP round trip", "probe": "Echo probes"}
    for label, runs in groups:
        tracked = [s["tracking"] for s in runs if s.get("tracking")]
        for signal in SIGNALS:
            results = [(tr, tr["signals"][signal]) for tr in tracked if tr["signals"].get(signal)]
            if not results:
                continue
            single = results[0][1] if len(results) == 1 else {}
            col = lambda key: _pooled([r[key] for _, r in results])  # noqa: E731
            truth = (f"{np.median([tr['truth_p50_ms'] for tr, _ in results]):.1f} / "
                     f"{np.median([tr['truth_p95_ms'] for tr, _ in results]):.1f} ms")
            estimate = (f"{np.median([r['estimate_p50_ms'] for _, r in results]):.1f} / "
                        f"{np.median([r['estimate_p95_ms'] for _, r in results]):.1f} ms"
                        f"{_mark(single, 'control_p95')}")
            lines.append(
                f"| {label} | {names[signal]} | {len(results)} | {truth} | {estimate} "
                f"| {col('median_error_ms')}{_mark(single, 'median_error')} "
                f"| {col('p95_error_ms')}{_mark(single, 'p95_error')} "
                f"| {_pooled([r['lag_ms'] for _, r in results])}{_mark(single, 'lag')} "
                f"| {col('median_error_at_best_lag_ms')} | {col('detection_delay_ms')} |"
            )
    lines.append("")
    lines.append(
        f"Pass marks: median error ≤ {MARK_MEDIAN_ERROR_MS:g} ms, error p95 ≤ "
        f"{MARK_P95_ERROR_MS:g} ms, lag ≤ {MARK_LAG_MS:g} ms; on the control run, "
        f"estimate p95 ≤ {MARK_CONTROL_P95_MS:g} ms. Detection delay is the time from the "
        f"true added delay crossing {DETECT_THRESHOLD_MS:g} ms to the estimate crossing it."
    )
    return "\n".join(lines) + "\n"


def marks_summary(groups: list[tuple[str, list[dict]]]) -> list[str]:
    """One line per scenario and signal saying which pass marks every run met."""
    out = []
    for label, runs in groups:
        for signal in SIGNALS:
            results = [s["tracking"]["signals"][signal] for s in runs
                       if s.get("tracking") and s["tracking"]["signals"].get(signal)
                       and s["tracking"]["signals"][signal].get("marks")]
            if not results:
                continue
            failed = sorted({k for r in results for k, ok in r["marks"].items() if not ok})
            verdict = "all marks met" if not failed else "missed: " + ", ".join(failed)
            out.append(f"{label} / {signal}: {verdict} ({len(results)} run(s))")
    return out
