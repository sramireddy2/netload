"""Plots: one time-series figure per run, one comparison figure per suite."""

from __future__ import annotations

import json
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402

from .analyze import load_probe, load_queue, percentile  # noqa: E402
from .control import MARK_GOODPUT_PCT, MARK_P95_MS  # noqa: E402
from .topology import Link  # noqa: E402
from .tracking import (BIN_S, MARK_MEDIAN_ERROR_MS, MARK_P95_ERROR_MS, SIGNALS,  # noqa: E402
                       binned_median, estimate_series, load_telemetry, truth_series)

BLUE = "#257de0"     # series 1: what the probe flow measured
ORANGE = "#f47230"   # series 2: what the queue backlog predicts
INK = "#191919"
INK_2 = "#666666"
GRID = "#e7e7e7"
AXIS = "#c2c2c2"
BAND = "#f2f2f2"     # shading for the load phase


def _style(ax) -> None:
    for side in ("top", "right"):
        ax.spines[side].set_visible(False)
    for side in ("left", "bottom"):
        ax.spines[side].set_color(AXIS)
    ax.tick_params(colors=INK_2, labelsize=9, length=3, color=AXIS)
    ax.grid(axis="y", color=GRID, linewidth=0.8)
    ax.set_axisbelow(True)


def _rolling_mbit(queue: list[dict], window: int = 10) -> tuple[list[float], list[float]]:
    """Throughput through the bottleneck over a sliding window of samples."""
    xs, ys = [], []
    for i in range(window, len(queue)):
        a, b = queue[i - window], queue[i]
        dt = b["time_s"] - a["time_s"]
        if dt > 0:
            xs.append(b["time_s"])
            ys.append((b["sent_bytes"] - a["sent_bytes"]) * 8 / dt / 1e6)
    return xs, ys


def plot_run(run_dir: Path, summary: dict) -> Path:
    meta = json.loads((run_dir / "meta.json").read_text())
    link = Link(**meta["scenario"]["link"])
    t0 = meta["probe_start"]
    load_a, load_b = meta["load_start"] - t0, meta["load_end"] - t0
    idle = summary["idle_rtt_ms"]

    samples, _ = load_probe(run_dir, meta["clock_anchor"])
    queue = load_queue(run_dir)

    fig, (ax1, ax2) = plt.subplots(
        2, 1, figsize=(9, 6.4), sharex=True, gridspec_kw={"height_ratios": [2, 1]}
    )

    for ax in (ax1, ax2):
        _style(ax)
        ax.axvspan(load_a, load_b, color=BAND, lw=0)

    # Top: latency another flow experiences.
    ax1.plot([s - t0 for s, r in samples if r is not None],
             [r for _, r in samples if r is not None],
             color=BLUE, lw=1.5, label="Measured by the probe flow")
    ax1.plot([q["time_s"] - t0 for q in queue],
             [idle + link.backlog_to_ms(q["backlog_bytes"]) for q in queue],
             color=ORANGE, lw=1.2, label="Predicted from queue backlog")
    lost = [s - t0 for s, r in samples if r is None]
    if lost:
        ax1.plot(lost, [0] * len(lost), linestyle="none", marker="|", markersize=8,
                 color=INK_2, label="Lost probe", clip_on=False)
    ax1.axhline(idle, color=AXIS, lw=1, ls="--")
    # Headroom so the phase label never sits on the data.
    ax1.set_ylim(0, max(ax1.get_ylim()[1], idle * 1.5) * 1.12)
    ax1.set_ylabel("Round trip (ms)", color=INK_2, fontsize=9)
    # Legend sits above the plot area, clear of the data.
    ax1.legend(loc="lower left", bbox_to_anchor=(0, 1.0), ncol=3, frameon=False,
               fontsize=9, labelcolor=INK_2, borderaxespad=0.2, handlelength=1.6)
    ax1.text(load_a + 0.5, ax1.get_ylim()[1] * 0.985, "upload running",
             color=INK_2, fontsize=9, va="top")

    # Bottom: bytes actually leaving the bottleneck.
    xs, ys = _rolling_mbit(queue)
    ax2.plot([x - t0 for x in xs], ys, color=INK, lw=1.5)
    ax2.axhline(link.rate_mbit, color=AXIS, lw=1, ls="--")
    ax2.text(0.2, link.rate_mbit * 1.03, f"link rate {link.rate_mbit:g} Mbit/s",
             color=INK_2, fontsize=9, va="bottom")
    ax2.set_ylim(0, link.rate_mbit * 1.25)
    ax2.set_ylabel("Through bottleneck (Mbit/s)", color=INK_2, fontsize=9)
    ax2.set_xlabel("Seconds", color=INK_2, fontsize=9)
    ax2.set_xlim(0, meta["scenario"]["idle_before_s"] + meta["scenario"]["load_s"]
                 + meta["scenario"]["idle_after_s"])

    a = summary["added_latency_ms"]
    fig.suptitle(summary["description"], x=0.065, y=0.975, ha="left", color=INK, fontsize=13)
    fig.text(
        0.065, 0.918,
        f"{link.rate_mbit:g} Mbit/s link, {link.queue_ms:g} ms queue, idle round trip "
        f"{idle:.1f} ms (dashed).  Added latency p95 {a['p95']:.0f} ms, "
        f"goodput {summary['goodput_pct_of_capacity']:.0f}% of capacity.",
        color=INK_2, fontsize=9.5,
    )
    fig.subplots_adjust(left=0.065, right=0.98, top=0.85, bottom=0.08, hspace=0.12)

    out = run_dir / "plot.png"
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out


def plot_suite(summaries: list[dict], out: Path) -> Path:
    labels = [s["description"] for s in summaries]
    latency = [s["added_latency_ms"]["p95"] for s in summaries]
    goodput = [s["goodput_pct_of_capacity"] for s in summaries]
    ys = list(range(len(summaries)))[::-1]  # first scenario at the top

    fig, (ax1, ax2) = plt.subplots(1, 2, figsize=(10, 1.2 + 0.6 * len(summaries)), sharey=True)
    for ax, values, title, fmt in (
        # Sub-10 ms latencies keep a decimal, or they would all read as "0 ms".
        (ax1, latency, "Added latency to another flow, p95 (ms)",
         lambda v: f"{v:.1f} ms" if v < 10 else f"{v:.0f} ms"),
        (ax2, goodput, "Goodput (% of link capacity)", lambda v: f"{v:.0f}%"),
    ):
        for side in ("top", "right", "bottom"):
            ax.spines[side].set_visible(False)
        ax.spines["left"].set_color(AXIS)
        ax.tick_params(axis="x", bottom=False, labelbottom=False)
        ax.tick_params(axis="y", length=0, labelsize=9.5, labelcolor=INK)
        ax.barh(ys, values, height=0.55, color=BLUE)
        span = max(values) if max(values) > 0 else 1
        for y, v in zip(ys, values):
            ax.text(v + span * 0.015, y, fmt(v), va="center", color=INK, fontsize=9.5)
        ax.set_xlim(0, span * 1.15)
        ax.set_title(title, loc="left", color=INK_2, fontsize=9.5)
    ax1.set_yticks(ys)
    ax1.set_yticklabels(labels)

    fig.tight_layout()
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out


def plot_repeats(groups: list[tuple[str, list[dict]]], out: Path) -> Path:
    """Repeated runs of each scenario: one dot per run, a tick at the median.

    `groups` is (label, summaries of that scenario's runs), in display order.
    Run-to-run spread on a shared VM is about a millisecond, so differences
    smaller than the spread of the dots mean nothing.
    """
    ys = list(range(len(groups)))[::-1]  # first scenario at the top
    fig, axes = plt.subplots(1, 2, figsize=(10, 1.5 + 0.5 * len(groups)), sharey=True)
    for ax, key in zip(axes, ("p95", "p99")):
        rows = [sorted(s["added_latency_ms"][key] for s in runs) for _, runs in groups]
        span = max(max(r) for r in rows) or 1.0
        for side in ("top", "right"):
            ax.spines[side].set_visible(False)
        for side in ("left", "bottom"):
            ax.spines[side].set_color(AXIS)
        ax.tick_params(axis="x", colors=INK_2, labelsize=9, length=3, color=AXIS)
        ax.tick_params(axis="y", length=0, labelsize=9.5, labelcolor=INK)
        ax.grid(axis="x", color=GRID, linewidth=0.8)
        ax.set_axisbelow(True)
        for y, values in zip(ys, rows):
            median = percentile(values, 50)
            ax.plot(values, [y] * len(values), linestyle="none", marker="o", markersize=8,
                    color=BLUE, markeredgecolor="white", markeredgewidth=1.5, zorder=3)
            ax.plot([median, median], [y - 0.28, y + 0.28], color=INK, lw=2,
                    solid_capstyle="round", zorder=4)
            ax.text(max(values) + span * 0.03, y, f"{median:.1f} ms", va="center",
                    color=INK, fontsize=9.5)
        ax.set_xlim(0, span * 1.2)
        ax.set_ylim(-0.6, len(groups) - 0.4)
        ax.set_title(f"Added latency to another flow, {key} (ms)", loc="left",
                     color=INK_2, fontsize=9.5)
    axes[0].set_yticks(ys)
    axes[0].set_yticklabels([f"{label}  (n={len(runs)})" for label, runs in groups])
    fig.text(0.01, 0.01, "Each dot is one 60 s run; the bar and the number are the median.",
             color=INK_2, fontsize=9)
    fig.tight_layout(rect=(0, 0.04, 1, 1))
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out


SIGNAL_STYLE = {
    # signal: (colour, marker, label)
    "tcp": (BLUE, "o", "netload's estimate from the TCP round trip"),
    "probe": (ORANGE, "s", "netload's estimate from its echo probes"),
}


def plot_tracking(run_dir: Path, summary: dict) -> Path | None:
    """netload's delay estimates over the independent probe's measurement, and
    the difference between them. None if the run has no telemetry."""
    if not summary.get("tracking") or not (run_dir / "telemetry.jsonl").is_file():
        return None
    import numpy as np

    meta = json.loads((run_dir / "meta.json").read_text())
    scn = meta["scenario"]
    t0 = meta["probe_start"]
    idle = summary["idle_rtt_ms"]
    samples, _ = load_probe(run_dir, meta["clock_anchor"])
    tel = load_telemetry(run_dir / "telemetry.jsonl")
    start = max(meta["load_start"], tel["est"][0]["t"])
    end = min(meta["load_end"], tel["est"][-1]["t"])

    fig, (ax1, ax2) = plt.subplots(
        2, 1, figsize=(9, 6.4), sharex=True, gridspec_kw={"height_ratios": [2, 1]}
    )
    for ax in (ax1, ax2):
        _style(ax)
        ax.axvspan(meta["load_start"] - t0, meta["load_end"] - t0, color=BAND, lw=0)

    # Top: the truth underneath, the two estimates over it.
    ax1.plot([s - t0 for s, r in samples if r is not None],
             [r - idle for _, r in samples if r is not None],
             color=INK, lw=2.2, label="Measured by the independent probe flow")
    edges = np.arange(start, end + BIN_S, BIN_S)
    centres = (edges[:-1] + edges[1:]) / 2 - t0
    truth_bins = binned_median(*truth_series(samples, idle, start, end), edges)
    for signal in SIGNALS:
        colour, _, label = SIGNAL_STYLE[signal]
        times, values = estimate_series(tel, signal)
        if len(times) == 0:
            continue
        ax1.plot(times - t0, values, color=colour, lw=1.3, label=label)
        # Bottom: estimate minus truth, bin by bin.
        ax2.plot(centres, binned_median(times, values, edges) - truth_bins, color=colour, lw=1.3)
    ax1.set_ylim(min(-2, ax1.get_ylim()[0]), max(ax1.get_ylim()[1], 10) * 1.12)
    ax1.set_ylabel("Added delay (ms)", color=INK_2, fontsize=9)
    ax1.legend(loc="lower left", bbox_to_anchor=(0, 1.0), ncol=1, frameon=False,
               fontsize=9, labelcolor=INK_2, borderaxespad=0.2, handlelength=1.6)
    ax1.text(meta["load_start"] - t0 + 0.5, ax1.get_ylim()[1] * 0.985, "upload running",
             color=INK_2, fontsize=9, va="top")
    cross = meta.get("cross")
    if cross:
        for ax in (ax1, ax2):
            ax.axvline(cross["start"] - t0, color=AXIS, lw=1)
            ax.axvline(cross["end"] - t0, color=AXIS, lw=1)
        ax1.text((cross["start"] + cross["end"]) / 2 - t0, ax1.get_ylim()[1] * 0.985,
                 "competing upload", color=INK_2, fontsize=9, va="top", ha="center")

    ax2.axhline(0, color=AXIS, lw=1)
    low, high = ax2.get_ylim()
    reach = max(abs(low), abs(high), 5)
    ax2.set_ylim(-reach, reach)
    ax2.set_ylabel("Estimate minus measured (ms)", color=INK_2, fontsize=9)
    ax2.set_xlabel("Seconds", color=INK_2, fontsize=9)
    ax2.set_xlim(0, scn["idle_before_s"] + scn["load_s"] + scn["idle_after_s"])

    parts = []
    for signal, name in (("tcp", "TCP"), ("probe", "echo probes")):
        r = summary["tracking"]["signals"].get(signal)
        if r:
            lag = "" if r["lag_ms"] is None else f", lag {r['lag_ms']:.0f} ms"
            parts.append(f"{name}: median error {r['median_error_ms']:.1f} ms{lag}")
    fig.suptitle(summary["description"], x=0.075, y=0.975, ha="left", color=INK, fontsize=13)
    fig.text(0.075, 0.922, "netload's own estimate of added delay, against what an independent "
             "probe flow measured.", color=INK_2, fontsize=9.5)
    fig.text(0.075, 0.892, ";  ".join(parts) + ".", color=INK_2, fontsize=9.5)
    fig.subplots_adjust(left=0.075, right=0.98, top=0.755, bottom=0.08, hspace=0.12)

    out = run_dir / "tracking.png"
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out


def plot_tracking_suite(groups: list[tuple[str, list[dict]]], out: Path) -> Path | None:
    """Estimate-versus-truth error for each scenario and signal: one mark per
    run, a tick at the median, the pass mark as a dashed line."""
    groups = [(label, [s for s in runs if s.get("tracking")]) for label, runs in groups]
    groups = [(label, runs) for label, runs in groups if runs]
    if not groups:
        return None
    ys = list(range(len(groups)))[::-1]
    panels = (("median_error_ms", "Median error (ms)", MARK_MEDIAN_ERROR_MS),
              ("p95_error_ms", "Error, worst 5% of the time (ms)", MARK_P95_ERROR_MS))
    fig, axes = plt.subplots(1, 2, figsize=(10.5, 1.9 + 0.75 * len(groups)), sharey=True)
    for ax, (key, title, mark) in zip(axes, panels):
        for side in ("top", "right"):
            ax.spines[side].set_visible(False)
        for side in ("left", "bottom"):
            ax.spines[side].set_color(AXIS)
        ax.tick_params(axis="x", colors=INK_2, labelsize=9, length=3, color=AXIS)
        ax.tick_params(axis="y", length=0, labelsize=9.5, labelcolor=INK)
        ax.grid(axis="x", color=GRID, linewidth=0.8)
        ax.set_axisbelow(True)
        span = mark
        rows = []
        for y, (_, runs) in zip(ys, groups):
            for signal, offset in (("tcp", 0.17), ("probe", -0.17)):
                values = sorted(s["tracking"]["signals"][signal][key] for s in runs
                                if s["tracking"]["signals"].get(signal))
                if values:
                    rows.append((y + offset, signal, values))
                    span = max(span, values[-1])
        for y, signal, values in rows:
            colour, marker, _ = SIGNAL_STYLE[signal]
            median = percentile(values, 50)
            ax.plot(values, [y] * len(values), linestyle="none", marker=marker, markersize=8,
                    color=colour, markeredgecolor="white", markeredgewidth=1.5, zorder=3)
            if len(values) > 1:
                ax.plot([median, median], [y - 0.13, y + 0.13], color=INK, lw=2,
                        solid_capstyle="round", zorder=4)
            ax.text(values[-1] + span * 0.05, y, f"{median:.1f} ms", va="center",
                    color=INK, fontsize=9)
        ax.axvline(mark, color=INK_2, lw=1.5, ls=(0, (6, 4)), zorder=2)
        ax.text(mark + span * 0.02, len(groups) - 0.42, f"pass mark {mark:g} ms", color=INK_2,
                fontsize=9, ha="left", va="bottom")
        ax.set_xlim(0, span * 1.22)
        ax.set_ylim(-0.6, len(groups) - 0.1)
        ax.set_title(title, loc="left", color=INK_2, fontsize=9.5, pad=14)
    axes[0].set_yticks(ys)
    runs_each = max(len(runs) for _, runs in groups)
    axes[0].set_yticklabels([label for label, _ in groups])
    handles = [plt.Line2D([], [], linestyle="none", marker=SIGNAL_STYLE[s][1], markersize=8,
                          color=SIGNAL_STYLE[s][0], markeredgecolor="white", markeredgewidth=1.5,
                          label=name)
               for s, name in (("tcp", "From the TCP round trip"), ("probe", "From echo probes"))]
    fig.legend(handles=handles, loc="lower left", bbox_to_anchor=(0.01, 0.045), ncol=2,
               frameon=False, fontsize=9, labelcolor=INK_2)
    note = ("Each mark is one 60 s run; the bar and the number are the median."
            if runs_each > 1 else "One 60 s run per scenario.")
    fig.text(0.02, 0.02, "Error of netload's estimate of added delay, judged against an "
             "independent probe flow.  " + note, color=INK_2, fontsize=9, ha="left")
    fig.tight_layout(rect=(0, 0.12, 1, 1))
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out


def plot_control(run_dir: Path, summary: dict) -> Path | None:
    """An adaptive run: the rate netload allowed itself and what got through,
    over the delay other traffic saw. None if netload did not adapt."""
    c = summary.get("control")
    if not c or not (run_dir / "telemetry.jsonl").is_file():
        return None
    meta = json.loads((run_dir / "meta.json").read_text())
    scn = meta["scenario"]
    t0 = meta["probe_start"]
    idle = summary["idle_rtt_ms"]
    capacity = meta["payload_capacity_bps"] / 1e6
    samples, _ = load_probe(run_dir, meta["clock_anchor"])
    ctl = load_telemetry(run_dir / "telemetry.jsonl")["ctl"]

    fig, (ax1, ax2) = plt.subplots(2, 1, figsize=(9, 6.8), sharex=True)
    for ax in (ax1, ax2):
        _style(ax)
        ax.axvspan(meta["load_start"] - t0, meta["load_end"] - t0, color=BAND, lw=0)

    # Top: rates.
    times = [r["t"] - t0 for r in ctl]
    allowed = [r["rate_bps"] / 1e6 for r in ctl]
    delivered = [(r["t"] - t0, r["delivered_bps"] / 1e6) for r in ctl
                 if r.get("delivered_bps") is not None]
    ax1.plot([t for t, _ in delivered], [v for _, v in delivered], color=ORANGE, lw=1.2,
             label="Rate that got through (acknowledged by the receiver)")
    ax1.plot(times, allowed, color=BLUE, lw=2, drawstyle="steps-post",
             label="Rate netload allowed itself")
    for event, marker, label in (("cut_delay", "v", "Cut: delay over the threshold"),
                                 ("cut_loss", "X", "Cut: packets lost"),
                                 ("backoff", "s", "Cut: no measurement"),
                                 ("rebase", "D", "Path re-measured (not a cut)")):
        hits = [(r["t"] - t0, r["rate_bps"] / 1e6) for r in ctl if r.get("event") == event]
        if hits:
            ax1.plot([t for t, _ in hits], [v for _, v in hits], linestyle="none", marker=marker,
                     markersize=8, color=INK, markeredgecolor="white", markeredgewidth=1.5,
                     zorder=4, label=label)
    x_end = scn["idle_before_s"] + scn["load_s"] + scn["idle_after_s"]
    events = meta.get("events") or {}
    slow = events.get("slow") if "end" in (events.get("slow") or {}) else None
    longer = events.get("longer") if "after" in (events.get("longer") or {}) else None
    if slow:
        # What the link can carry, as a line that steps down and back up.
        low = slow["payload_capacity_bps"] / 1e6
        ax1.plot([0, slow["start"] - t0, slow["start"] - t0, slow["end"] - t0, slow["end"] - t0, x_end],
                 [capacity, capacity, low, low, capacity, capacity],
                 color=INK_2, lw=1.5, ls=(0, (6, 4)))
    else:
        ax1.axhline(capacity, color=INK_2, lw=1.5, ls=(0, (6, 4)))
    top = max(capacity * 1.22, max(allowed) * 1.08)
    ax1.set_ylim(0, top)
    label_box = {"facecolor": "white", "edgecolor": "none", "alpha": 0.85, "pad": 1.5}
    ax1.text(x_end - 0.6, capacity + top * 0.02, f"the link can carry {capacity:.1f} Mbit/s",
             color=INK_2, fontsize=9, va="bottom", ha="right", bbox=label_box)
    ax1.set_ylabel("Rate (Mbit/s)", color=INK_2, fontsize=9)
    ax1.legend(loc="lower left", bbox_to_anchor=(0, 1.0), ncol=2, frameon=False, fontsize=9,
               labelcolor=INK_2, borderaxespad=0.2, handlelength=1.6, columnspacing=1.6)

    # Bottom: what other traffic experienced.
    # After a path change the longer path is the new "nothing added".
    def added(sent: float, rtt: float) -> float:
        return rtt - idle - (longer["by_ms"] if longer and sent > longer["after"] else 0.0)
    seen = [(sent - t0, added(sent, r)) for sent, r in samples if r is not None]
    ax2.plot([x for x, _ in seen], [y for _, y in seen], color=INK, lw=1.3)
    peak = max((y for _, y in seen), default=0)
    reach = max(peak * 1.1, MARK_P95_MS * 1.35)
    ax2.set_ylim(min(-2, ax2.get_ylim()[0]), reach)
    marks = [(MARK_P95_MS, f"target: under {MARK_P95_MS:g} ms 95% of the time")]
    threshold = None if c.get("budget_ms") is None else c["budget_ms"] * 2 / 3
    if threshold:
        marks.append((threshold, f"netload cuts when its own estimate passes {threshold:g} ms"))
    for level, text in marks:
        ax2.axhline(level, color=INK_2, lw=1.5, ls=(0, (6, 4)))
        ax2.text(x_end - 0.6, level + reach * 0.02, text, color=INK_2, fontsize=9,
                 va="bottom", ha="right", bbox=label_box)
    ax2.set_ylabel("Delay added for other traffic (ms)", color=INK_2, fontsize=9)
    ax2.set_xlabel("Seconds", color=INK_2, fontsize=9)
    ax2.set_xlim(0, x_end)
    cross = meta.get("cross")
    if cross:
        for ax in (ax1, ax2):
            ax.axvline(cross["start"] - t0, color=AXIS, lw=1)
            ax.axvline(cross["end"] - t0, color=AXIS, lw=1)
        ax2.text((cross["start"] + cross["end"]) / 2 - t0, reach * 0.985, "competing upload",
                 color=INK_2, fontsize=9, va="top", ha="center")
    if slow:
        for ax in (ax1, ax2):
            ax.axvline(slow["start"] - t0, color=AXIS, lw=1)
            ax.axvline(slow["end"] - t0, color=AXIS, lw=1)
        ax2.text((slow["start"] + slow["end"]) / 2 - t0, reach * 0.985, "link at half speed",
                 color=INK_2, fontsize=9, va="top", ha="center")
    if longer:
        for ax in (ax1, ax2):
            ax.axvline(longer["after"] - t0, color=AXIS, lw=1)
        ax2.text(longer["after"] - t0 + 0.8, reach * 0.985,
                 f"path {longer['by_ms']:g} ms longer from here\n(not counted as added delay)",
                 color=INK_2, fontsize=9, va="top", ha="left", linespacing=1.4)

    cuts = sum(c["cuts"].values())
    fig.suptitle(summary["description"], x=0.075, y=0.978, ha="left", color=INK, fontsize=13)
    fig.text(0.075, 0.93, f"Goodput {c['goodput_pct']:.0f}% of what the link can carry "
             f"(target: at least {MARK_GOODPUT_PCT:g}%), with {cuts} rate "
             f"cut{'' if cuts == 1 else 's'} in {meta['load_end'] - meta['load_start']:.0f} s.",
             color=INK_2, fontsize=9.5)
    second = (f"Added delay {c['added_p95_ms']:.1f} ms at the 95th percentile "
              f"(target: at most {MARK_P95_MS:g} ms), measured by an independent probe flow.")
    if c.get("recovered") is not None:
        took = "never" if not c["recovered"] else f"after {c['recovery_s']:.1f} s"
        limit = "" if c.get("recovery_limit_s") is None else f" (target: within {c['recovery_limit_s']:g} s)"
        second = (f"Back at 80% of the link {took}{limit}. Added delay {c['added_p95_ms']:.1f} ms "
                  f"at the 95th percentile" + (", outside the marked span." if c.get("delay_skipped_s") else "."))
    fig.text(0.075, 0.902, second, color=INK_2, fontsize=9.5)
    fig.subplots_adjust(left=0.075, right=0.98, top=0.8, bottom=0.075, hspace=0.12)

    out = run_dir / "control.png"
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out


def plot_control_suite(groups: list[tuple[str, list[dict]]], out: Path) -> Path | None:
    """The two targets for each adaptive scenario: one mark per run, a tick at
    the median, the target as a dashed line."""
    groups = [(label, [s for s in runs if s.get("control")]) for label, runs in groups]
    groups = [(label, runs) for label, runs in groups if runs]
    if not groups:
        return None
    ys = list(range(len(groups)))[::-1]
    panels = [("goodput_pct", "Goodput (% of what the link could carry)", MARK_GOODPUT_PCT,
               "%", "target: at least", 100.0),
              ("added_p95_ms", "Added delay, worst 5% of the time (ms)", MARK_P95_MS,
               " ms", "target: at most", 0.0)]
    gate_of = {"goodput_pct": "goodput", "added_p95_ms": "p95", "recovery_s": "recovery"}
    if any(s["control"].get("recovered") is not None for _, runs in groups for s in runs):
        # No single target here: each scenario has its own limit, drawn on its row.
        panels.append(("recovery_s", "Back at 80% of the link after (s)", None, " s", "", 12.0))
    fig, axes = plt.subplots(1, len(panels), figsize=(5.25 * len(panels), 1.9 + 0.75 * len(groups)),
                             sharey=True)
    for ax, (key, title, mark, unit, mark_text, least_span) in zip(axes, panels):
        for side in ("top", "right"):
            ax.spines[side].set_visible(False)
        for side in ("left", "bottom"):
            ax.spines[side].set_color(AXIS)
        ax.tick_params(axis="x", colors=INK_2, labelsize=9, length=3, color=AXIS)
        ax.tick_params(axis="y", length=0, labelsize=9.5, labelcolor=INK)
        ax.grid(axis="x", color=GRID, linewidth=0.8)
        ax.set_axisbelow(True)
        rows = [(y, sorted(s["control"][key] for s in runs if s["control"].get(key) is not None),
                 # Does this number count towards a target for this scenario?
                 runs[0]["control"].get("gate", True)
                 and gate_of[key] in (runs[0]["control"].get("gates") or ["goodput", "p95"]))
                for y, (_, runs) in zip(ys, groups)]
        limits = [(y, runs[0]["control"].get("recovery_limit_s")) for y, (_, runs) in zip(ys, groups)]
        limits = [(y, limit) for y, limit in limits if limit is not None] if mark is None else []
        span = max([mark or 0.0, least_span] + [values[-1] for _, values, _ in rows if values]
                   + [limit for _, limit in limits])
        for y, values, counts in rows:
            if not values:
                continue
            median = percentile(values, 50)
            if counts:
                ax.plot(values, [y] * len(values), linestyle="none", marker="o", markersize=8,
                        color=BLUE, markeredgecolor="white", markeredgewidth=1.5, zorder=3)
            else:  # for information: a ring
                ax.plot(values, [y] * len(values), linestyle="none", marker="o", markersize=7,
                        markerfacecolor="white", markeredgecolor=BLUE, markeredgewidth=1.8, zorder=3)
            if len(values) > 1:
                ax.plot([median, median], [y - 0.16, y + 0.16], color=INK, lw=2,
                        solid_capstyle="round", zorder=4)
            # The number sits right of the marks, and right of the row's own
            # limit if that is further out, so it never covers the limit.
            edge = max([values[-1]] + [limit for row, limit in limits if row == y])
            ax.text(edge + span * 0.05, y, f"{median:.1f}{unit}", va="center",
                    color=INK, fontsize=9, zorder=5,
                    bbox={"facecolor": "white", "edgecolor": "none", "pad": 1.5})
        if mark is not None:
            ax.axvline(mark, color=INK_2, lw=1.5, ls=(0, (6, 4)), zorder=2)
            ax.text(mark - span * 0.02 if key == "goodput_pct" else mark + span * 0.02,
                    len(groups) - 0.42, f"{mark_text} {mark:g}{unit}", color=INK_2, fontsize=9,
                    ha="right" if key == "goodput_pct" else "left", va="bottom")
        for y, limit in limits:
            ax.plot([limit, limit], [y - 0.34, y + 0.34], color=INK_2, lw=1.5, ls=(0, (6, 4)), zorder=2)
        if limits:
            ax.text(span * 1.22, len(groups) - 0.42, "dashed: each scenario's limit", color=INK_2,
                    fontsize=9, ha="right", va="bottom")
        ax.set_xlim(0, span * 1.22)
        ax.set_ylim(-0.6, len(groups) - 0.1)
        ax.set_title(title, loc="left", color=INK_2, fontsize=9.5, pad=14)
    axes[0].set_yticks(ys)
    axes[0].set_yticklabels([label for label, _ in groups])
    runs_each = max(len(runs) for _, runs in groups)
    note = ("Each mark is one run; the bar and the number are the median."
            if runs_each > 1 else "One run per scenario.")
    note += " Filled marks count towards a target; rings are for information."
    fig.text(0.02, 0.02, "netload choosing its own rate. Delay is what an independent probe "
             "flow saw, leaving out the time a competing upload ran.\n" + note, color=INK_2, fontsize=9, ha="left",
             linespacing=1.5)
    fig.tight_layout(rect=(0, 0.11, 1, 1))
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out


def plot_versus(groups: list[tuple[str, list[dict]]], out: Path) -> Path | None:
    """Head to head: one column per condition, senders down each column.
    Top row goodput, bottom row the delay other traffic saw. netload is drawn
    in colour, everything else in gray."""
    from .versus import CONDITIONS, SENDERS, matrix

    cells = matrix(groups)
    if not cells:
        return None
    senders = [s for s in SENDERS if any(k[0] == s for k in cells)]
    conditions = [c for c in CONDITIONS if any(k[1] == c for k in cells)]
    ys = list(range(len(senders)))[::-1]
    measures = (("goodput_pct", "Goodput, % of what the link could carry", MARK_GOODPUT_PCT, "%", 100.0),
                ("added_p95_ms", "Added delay for other traffic, p95 (ms)", MARK_P95_MS, " ms", 0.0))
    gray = "#b3b3b3"
    fig, axes = plt.subplots(2, len(conditions), squeeze=False, sharey=True,
                             figsize=(2.6 + 2.5 * len(conditions), 1.6 + 0.62 * len(senders) * 2))
    for row, (key, title, mark, unit, least) in enumerate(measures):
        medians = {k: percentile(sorted(v[key] for v in vs if v[key] is not None), 50)
                   for k, vs in cells.items()}
        span = max([mark, least] + [m for m in medians.values() if m == m])
        for col, cond in enumerate(conditions):
            ax = axes[row][col]
            for side in ("top", "right", "left"):
                ax.spines[side].set_visible(False)
            ax.spines["bottom"].set_color(AXIS)
            ax.tick_params(axis="x", colors=INK_2, labelsize=8.5, length=3, color=AXIS)
            ax.tick_params(axis="y", length=0, labelsize=9.5, labelcolor=INK)
            ax.grid(axis="x", color=GRID, linewidth=0.8)
            ax.set_axisbelow(True)
            for y, sender in zip(ys, senders):
                value = medians.get((sender, cond))
                if value is None or value != value:
                    continue
                ax.barh(y, value, height=0.6, color=BLUE if sender.startswith("netload") else gray,
                        zorder=2)
                ax.text(max(value, 0) + span * 0.04, y, f"{value:.0f}{unit}" if value >= 10
                        else f"{value:.1f}{unit}", va="center", color=INK, fontsize=8.5, zorder=4,
                        bbox={"facecolor": "white", "edgecolor": "none", "pad": 1.0})
            ax.axvline(mark, color=INK_2, lw=1.5, ls=(0, (6, 4)), zorder=3)
            ax.set_xlim(0, span * 1.32)
            ax.set_ylim(-0.6, len(senders) - 0.4)
            if row == 0:
                ax.set_title(CONDITIONS[cond], loc="left", color=INK, fontsize=10, pad=20)
            if col == 0:
                ax.text(0, len(senders) - 0.3, title, color=INK_2, fontsize=9.5, ha="left",
                        va="bottom", transform=ax.transData)
        axes[row][0].set_yticks(ys)
        axes[row][0].set_yticklabels([SENDERS[s] for s in senders])
    runs = sorted({len(vs) for vs in cells.values()})
    count = f"{runs[0]}" if len(runs) == 1 else f"{runs[0]} to {runs[-1]}"
    fig.text(0.01, 0.01,
             f"Medians of {count} clean run(s) per bar. Dashed: netload's targets (goodput at least "
             f"{MARK_GOODPUT_PCT:g}%, delay at most {MARK_P95_MS:g} ms). Delay is what an independent "
             "probe flow saw; it leaves out the time the competing upload ran\nand the 2 s after the "
             "link slowed. A missing bar: that sender was not run under that condition.",
             color=INK_2, fontsize=8.5, ha="left", linespacing=1.5)
    fig.tight_layout(rect=(0, 0.06, 1, 1))
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out



def plot_versus_scorecard(groups: list[tuple[str, list[dict]]], out: Path) -> Path | None:
    """Head to head as a scorecard: senders down, conditions across, each cell
    the goodput and the delay other traffic saw. A cell is tinted when it
    meets both of netload's targets; a figure that misses its target is bold."""
    from matplotlib.patches import Rectangle

    from .versus import CONDITIONS, SENDERS, matrix

    cells = matrix(groups)
    if not cells:
        return None
    senders = [s for s in SENDERS if any(k[0] == s for k in cells)]
    conditions = [c for c in CONDITIONS if any(k[1] == c for k in cells)]
    label_w, cell_w, cell_h, tally_w = 2.9, 1.75, 0.92, 1.3
    width = label_w + cell_w * len(conditions) + tally_w
    height = cell_h * len(senders)
    fig, ax = plt.subplots(figsize=(width * 0.98, height * 0.98 + 1.7))
    ax.set_xlim(0, width)
    ax.set_ylim(-0.05, height + 0.75)
    ax.axis("off")
    tint = "#dbe9fb"
    for col, cond in enumerate(conditions):
        ax.text(label_w + cell_w * (col + 0.5), height + 0.22, CONDITIONS[cond].replace(" for 20 s", ""),
                ha="center", va="bottom", color=INK, fontsize=9.5)
    ax.text(width - tally_w / 2, height + 0.22, "Meets both\ntargets", ha="center", va="bottom",
            color=INK_2, fontsize=9, linespacing=1.3)
    for row, sender in enumerate(senders):
        y = height - cell_h * (row + 1)
        ours = sender.startswith("netload")
        ax.text(label_w - 0.2, y + cell_h / 2, SENDERS[sender], ha="right", va="center", color=INK,
                fontsize=10, fontweight="bold" if ours else "normal")
        met = ran = 0
        for col, cond in enumerate(conditions):
            x = label_w + cell_w * col
            vs = cells.get((sender, cond))
            if not vs:
                ax.text(x + cell_w / 2, y + cell_h / 2, "not run", ha="center", va="center",
                        color=AXIS, fontsize=8.5)
                continue
            goodput = percentile(sorted(v["goodput_pct"] for v in vs), 50)
            delay = percentile(sorted(v["added_p95_ms"] for v in vs if v["added_p95_ms"] is not None), 50)
            # Judged as displayed, so a cap set at exactly the mark meets it.
            fast, quiet = round(goodput) >= MARK_GOODPUT_PCT, round(delay, 1) <= MARK_P95_MS
            ran += 1
            met += fast and quiet
            ax.add_patch(Rectangle((x + 0.04, y + 0.04), cell_w - 0.08, cell_h - 0.08,
                                   facecolor=tint if fast and quiet else "white",
                                   edgecolor=BLUE if ours else GRID, linewidth=1.4 if ours else 1.0))
            ax.text(x + cell_w / 2, y + cell_h * 0.64, f"{goodput:.0f}%", ha="center", va="center",
                    color=INK, fontsize=10.5, fontweight="normal" if fast else "bold")
            ax.text(x + cell_w / 2, y + cell_h * 0.32,
                    f"{delay:.0f} ms" if delay >= 10 else f"{delay:.1f} ms", ha="center", va="center",
                    color=INK if not quiet else INK_2, fontsize=9.5,
                    fontweight="normal" if quiet else "bold")
        ax.text(width - tally_w / 2, y + cell_h / 2, f"{met} of {ran}", ha="center", va="center",
                color=INK, fontsize=10.5, fontweight="bold" if ours else "normal")
    runs = sorted({len(vs) for vs in cells.values()})
    count = f"{runs[0]}" if len(runs) == 1 else f"{runs[0]} to {runs[-1]}"
    fig.suptitle("Same upload, different senders", x=0.012, y=0.985, ha="left", color=INK, fontsize=12.5)
    fig.text(0.012, 0.012,
             f"Each cell: goodput as % of what the link could carry, and under it the added delay other "
             f"traffic saw (p95). Tinted: meets both of netload's targets\n(at least "
             f"{MARK_GOODPUT_PCT:g}% and at most {MARK_P95_MS:g} ms); a figure in bold misses its target. "
             f"Medians of {count} clean run(s). Delay is from an independent probe flow and\nleaves out "
             "the time the competing upload itself ran. The fixed cap is set knowing the link's nominal "
             "speed.", color=INK_2, fontsize=8.5, ha="left", va="bottom", linespacing=1.5)
    fig.subplots_adjust(left=0.01, right=0.99, top=0.94, bottom=0.1)
    fig.savefig(out, dpi=150, facecolor="white")
    plt.close(fig)
    return out
