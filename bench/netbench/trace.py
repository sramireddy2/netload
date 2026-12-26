"""Turn a run's telemetry into a controller trace: every input the rate
controller was given and every decision it made, one tick per line.

The C++ test core/tests/replay_test.cpp feeds such a trace back through the
controller and requires the same decisions. That catches a change to the
controller that was not meant to change its behaviour. It cannot judge a
change that was meant to: the recorded link reacted to the recorded decisions,
so after the first different decision the rest of the trace no longer applies.

Format (text, space-separated):

    netload-control-trace 2
    # free-form comment lines
    config <budget_ns> <start_rate> <min_rate> <max_rate> <hold_when_crowded>
    <t_ns> <flags> <added_ns> <sent_rate> <delivered_rate> <window_ns> <base_rtt_ns> <packet_ns> <rate> <state> <event>

Rates are bytes per second. flags: 1 = a delay was measured, 2 = the rates are
set, 4 = packets were being lost. state and event are the numbers in
core/netload_core.h.
"""

from __future__ import annotations

import json
from pathlib import Path

STATES = {"startup": 0, "steady": 1, "holding": 2}
EVENTS = {"": 0, "cut_delay": 1, "cut_loss": 2, "backoff": 3, "rebase": 4}


def write_trace(telemetry: Path, out: Path, comment: str = "", seconds: float | None = None) -> int:
    """Write `telemetry`'s controller records to `out`; returns how many.
    `seconds` keeps only that much from the start."""
    lines, config = [], None
    with open(telemetry) as f:
        for raw in f:
            rec = json.loads(raw)
            if rec["type"] == "header":
                config = rec["config"]
                if rec["version"] < 3:
                    raise SystemExit("telemetry older than format 3 does not record the "
                                     "controller's inputs exactly; it cannot be replayed")
            elif rec["type"] == "reconnect" or (rec["type"] == "ctl" and rec["state"] == "silent"):
                # A trace is one controller's life: a new connection, or a
                # path that went silent, ends it (a fresh controller follows).
                break
            elif rec["type"] == "ctl":
                if seconds is not None and rec["t_ns"] > seconds * 1e9:
                    break
                if "packet_ns" not in rec:
                    raise SystemExit("this telemetry predates the packet time the controller is "
                                     "given (packet_ns); it cannot be replayed")
                has_delay = rec.get("added_ns") is not None
                has_rates = rec.get("sent_bps") is not None
                flags = (1 if has_delay else 0) | (2 if has_rates else 0) | (4 if rec.get("loss") else 0)
                lines.append(" ".join(str(v) for v in (
                    rec["t_ns"], flags, rec["added_ns"] if has_delay else 0,
                    rec["sent_bps"] // 8 if has_rates else 0,
                    rec["delivered_bps"] // 8 if has_rates else 0,
                    rec.get("window_ns", 0), rec.get("base_ns", 0), rec.get("packet_ns", 0),
                    rec["rate_bps"] // 8, STATES[rec["state"]], EVENTS[rec.get("event", "")])))
    if config is None or not config.get("adaptive") or not lines:
        raise SystemExit(f"{telemetry}: no controller records (was the transfer adaptive?)")
    head = ["netload-control-trace 2"]
    head += [f"# {line}" for line in comment.splitlines() if line]
    head.append("config {} {} {} {} {}".format(
        round(config["budget_ms"] * 1e6), config["start_rate_bps"] // 8, 0,
        max(config["rate_cap_bps"] // 8, 1) if config["rate_cap_bps"] else 0,
        1 if config.get("crowded") == "hold" else 0))
    out.write_text("\n".join(head + lines) + "\n", newline="\n")
    return len(lines)
