"""Judging a transfer that was interrupted on purpose.

Three things can break a transfer: the path (it goes silent), the sender (the
command is killed) and the receiver (it is killed and comes back). In each
case the file must still arrive intact, the transfer must continue from what
the receiver already holds rather than start over, and it must be sending
again, and back to speed, promptly once it can.

The referee is the router's own byte counter and the latency probe, not
anything netload says about itself, except for how much of the file it
re-sent, which only netload knows.
"""

from __future__ import annotations

import json
from pathlib import Path

import numpy as np

# Targets (PLAN.md, M6). Times count from the moment the transfer could
# continue: the path came back, the command was run again, or the receiver
# was listening again.
MARK_SENDING_AGAIN_S = 5.0
MARK_BACK_TO_SPEED_S = 10.0
# The router must be carrying this share of what it carried before the
# interruption for the transfer to count as back to speed...
BACK_SHARE = 0.9
# ...and this many bits per second for it to count as sending at all (the
# latency probe alone is under a tenth of this).
SENDING_BPS = 500_000
# File bytes sent twice: what was in flight when a connection was lost.
# (Measured: at most 0.59 MB. The first target, before measuring, was 4 MB.)
MARK_RESENT_BYTES = 1_000_000
# Added delay for other traffic, 95th percentile, outside the interruption
# and the transfer's first seconds: netload's default budget.
MARK_P95_MS = 15.0
STARTUP_S = 10.0   # the opening ramp, left out of the delay verdict
SETTLE_S = 10.0    # after the transfer continues: a second opening ramp


def _rate_bps(times: np.ndarray, sent: np.ndarray, at: np.ndarray, window_s: float) -> np.ndarray:
    """Bits per second the router forwarded over the `window_s` before each
    moment in `at`."""
    return (np.interp(at, times, sent) - np.interp(at - window_s, times, sent)) * 8 / window_s


def resume(run_dir: Path, meta: dict, samples: list[tuple[float, float | None]],
           idle_rtt: float, queue: list[dict]) -> dict | None:
    """Summary of one interrupted run, or None if the run was not one."""
    event = (meta.get("events") or {}).get("interrupt")
    if not event:
        return None
    problems = []
    load_start, load_end = meta["load_start"], meta["load_end"]
    if "start" not in event or "end" not in event or event["end"] >= load_end:
        return {"kind": event["kind"], "problems": ["the transfer ended before the interruption was over"]}
    start, end = event["start"], event["end"]
    result = json.loads((run_dir / "netload.json").read_text())

    times = np.array([q["time_s"] for q in queue])
    sent = np.array([q["sent_bytes"] for q in queue])
    before = float(np.median(_rate_bps(times, sent, np.arange(start - 8.0, start - 0.5, 0.1), 1.0)))
    after = times[(times > end) & (times <= load_end)]
    sending = after[_rate_bps(times, sent, after, 0.2) >= SENDING_BPS]
    back = after[_rate_bps(times, sent, after, 1.0) >= BACK_SHARE * before]
    sending_again_s = float(sending[0] - end) if len(sending) else None
    back_to_speed_s = float(back[0] - end) if len(back) else None
    # Did anything get through while the transfer could not continue? (During
    # an outage nothing can; after a kill nothing should.)
    during = times[(times > start + 1.0) & (times < end)]
    leaked = bool(len(during) and (_rate_bps(times, sent, during, 0.2) >= SENDING_BPS).any())

    # The file. A killed sender's second run reports only itself.
    size = result["bytes"]
    resumed_from = result.get("resumed_from", 0)
    resent = result["file_bytes_sent"] - (size - resumed_from)
    connections = result["connections"]

    # Reconnections, as netload recorded them.
    reconnects = []
    with open(run_dir / "telemetry.jsonl") as f:
        header = json.loads(f.readline())
        for line in f:
            if '"reconnect"' in line:
                rec = json.loads(line)
                reconnects.append({
                    "lost": (header["start_mono_ns"] + rec["lost_ns"]) / 1e9,
                    "back": (header["start_mono_ns"] + rec["t_ns"]) / 1e9,
                    "offset": rec["offset"], "why": rec.get("why", "")})

    # Delay for other traffic, away from the interruption.
    truth = [(s, rtt - idle_rtt) for s, rtt in samples if rtt is not None and load_start <= s <= load_end]
    t_arr = np.array([s for s, _ in truth])
    added = np.array([a for _, a in truth])
    calm = (t_arr >= load_start + STARTUP_S) & ~((t_arr >= start) & (t_arr <= end + SETTLE_S))
    settling = (t_arr > end) & (t_arr <= end + SETTLE_S)
    p95 = float(np.percentile(added[calm], 95)) if calm.any() else None
    worst_returning = float(added[settling].max()) if settling.any() else None

    kind = event["kind"]
    marks = {
        "intact": bool(meta.get("byte_identical")),
        "sending_again": sending_again_s is not None and sending_again_s <= MARK_SENDING_AGAIN_S,
        "back_to_speed": back_to_speed_s is not None and back_to_speed_s <= MARK_BACK_TO_SPEED_S,
        "resent": resent <= MARK_RESENT_BYTES,
        "p95": p95 is not None and p95 <= MARK_P95_MS,
    }
    if kind == "kill-sender":
        # The second run must begin exactly where the receiver's copy ended.
        marks["continued"] = resumed_from > 0 and resumed_from == event.get("partial_bytes")
    elif kind == "kill-receiver":
        marks["continued"] = connections >= 2 and all(r["offset"] > 0 for r in reconnects)
    else:
        # An outage short enough for the connection to survive needs no
        # reconnection; a longer one must continue, not start over.
        marks["continued"] = all(r["offset"] > 0 for r in reconnects) and resumed_from == 0

    return {
        "kind": kind,
        "interrupted_s": end - start,
        "interrupted_at_s": start - load_start,
        "rate_before_mbit": before / 1e6,
        "sending_again_s": sending_again_s,
        "back_to_speed_s": back_to_speed_s,
        "leaked": leaked,
        "connections": connections,
        "reconnects": [{"lost_s": r["lost"] - load_start, "back_s": r["back"] - load_start,
                        "offset": r["offset"], "why": r["why"]} for r in reconnects],
        "resumed_from": resumed_from,
        "partial_bytes_at_kill": event.get("partial_bytes"),
        "file_bytes": size,
        "resent_bytes": resent,
        "added_p95_ms": p95,
        "worst_returning_ms": worst_returning,
        "seconds": load_end - load_start,
        "marks": marks,
        "passed": all(marks.values()),
        "problems": problems,
    }


def _mark(ok: bool) -> str:
    return "ok" if ok else "MISS"


def _secs(value: float | None) -> str:
    return "never" if value is None else f"{value:.1f} s"


def resume_table(groups: list[tuple[str, list[dict]]]) -> str:
    """One row per interrupted run."""
    lines = [
        "| Scenario | File intact | Connections | Continued from | Sent twice | Sending again | Back to 90% | p95 added delay | Worst on return | Verdict |",
        "|---|---|---|---|---|---|---|---|---|---|",
    ]
    for label, runs in groups:
        for s in runs:
            r = s.get("resume")
            if not r or "marks" not in r:
                continue
            m = r["marks"]
            if r["kind"] == "kill-sender":
                where = f"{r['resumed_from'] / 1e6:.1f} MB (receiver held {r['partial_bytes_at_kill'] / 1e6:.1f} MB)"
            elif r["reconnects"]:
                where = ", ".join(f"{x['offset'] / 1e6:.1f} MB"
                                  + (" (replaced when probes returned)" if x.get("why") == "path_back" else "")
                                  for x in r["reconnects"])
            else:
                where = "no reconnection needed"
            lines.append(
                f"| {label} | {_mark(m['intact'])} | {r['connections']} | {where} ({_mark(m['continued'])}) "
                f"| {r['resent_bytes'] / 1e6:.2f} MB ({_mark(m['resent'])}) "
                f"| {_secs(r['sending_again_s'])} ({_mark(m['sending_again'])}) "
                f"| {_secs(r['back_to_speed_s'])} ({_mark(m['back_to_speed'])}) "
                f"| {r['added_p95_ms']:.1f} ms ({_mark(m['p95'])}) "
                f"| {r['worst_returning_ms']:.0f} ms "
                f"| {'PASS' if r['passed'] else 'MISS'} |")
    lines.append("")
    lines.append(f"Targets: sending again within {MARK_SENDING_AGAIN_S:g} s of being able to, back to "
                 f"{BACK_SHARE:.0%} of the earlier rate within {MARK_BACK_TO_SPEED_S:g} s, at most "
                 f"{MARK_RESENT_BYTES / 1e6:.1f} MB sent twice, p95 added delay at most {MARK_P95_MS:g} ms "
                 f"outside the interruption and the {SETTLE_S:g} s after it.")
    return "\n".join(lines) + "\n"
