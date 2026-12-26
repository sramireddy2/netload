"""Command line for the bench. Run from the bench/ directory as root:

    python3 -m netbench check              verify the emulated network is honest
    python3 -m netbench run unthrottled    run one scenario
    python3 -m netbench suite              run every baseline scenario and compare
    python3 -m netbench suite nl-both80    run the named scenarios and compare
    python3 -m netbench report DIR         re-analyse existing results (no root needed)
    python3 -m netbench compare DIR DIR .. pool repeated runs of the same scenarios
    python3 -m netbench list               list scenarios
    python3 -m netbench up | down          build or remove the network by hand
"""

from __future__ import annotations

import argparse
import json
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from . import topology as t
from .analyze import percentile, repeats_table, summarize, table
from .control import control_table, control_verdicts
from .plot import (plot_control, plot_control_suite, plot_repeats, plot_run, plot_suite,
                   plot_tracking, plot_tracking_suite, plot_versus, plot_versus_scorecard)
from .runner import BASELINES, SCENARIOS, load_cmd, probe_cmd, run_scenario, start_servers, stop_all
from .topology import Link
from .trace import write_trace
from .resume import resume_table
from .versus import versus_table
from .tracking import marks_summary, tracking_table

RESULTS = Path(__file__).resolve().parents[1] / "results"


def stamp() -> str:
    return time.strftime("%Y%m%d-%H%M%S")


def tracking_report(groups: list[tuple[str, list[dict]]], out_dir: Path) -> str:
    """If any run carries netload telemetry, the estimate-versus-truth table
    and figure for them; otherwise an empty string."""
    if not any(s.get("tracking") for _, runs in groups for s in runs):
        return ""
    plot_tracking_suite(groups, out_dir / "tracking.png")
    text = "\nnetload's delay estimate against the independent probe:\n\n" + tracking_table(groups)
    verdicts = marks_summary(groups)
    if verdicts:
        text += "\n" + "".join(f"- {v}\n" for v in verdicts)
    return text


def versus_report(groups: list[tuple[str, list[dict]]], out_dir: Path) -> str:
    """The head-to-head tables and chart, if any run belongs to that comparison."""
    report = versus_table(groups)
    if report:
        plot_versus(groups, out_dir / "versus.png")
        plot_versus_scorecard(groups, out_dir / "versus_scorecard.png")
    return report


def resume_report(groups: list[tuple[str, list[dict]]]) -> str:
    """The table judging interrupted transfers, if any run was one."""
    if not any(s.get("resume") for _, runs in groups for s in runs):
        return ""
    return "\nInterrupted transfers:\n\n" + resume_table(groups)


def control_report(groups: list[tuple[str, list[dict]]], out_dir: Path) -> str:
    """If netload chose its own rate in any run, the table and figure judging
    how well; otherwise an empty string."""
    if not any(s.get("control") for _, runs in groups for s in runs):
        return ""
    plot_control_suite(groups, out_dir / "control.png")
    text = "\nnetload choosing its own rate:\n\n" + control_table(groups)
    return text + "\n" + "".join(f"- {v}\n" for v in control_verdicts(groups))


def run_one(name: str, out_dir: Path) -> dict:
    scn = SCENARIOS[name]
    print(f"[{name}] {scn.description}: {scn.total_s:g} s ...", flush=True)
    run_scenario(scn, out_dir)
    summary = summarize(out_dir)
    (out_dir / "summary.json").write_text(json.dumps(summary, indent=2))
    plot_run(out_dir, summary)
    plot_tracking(out_dir, summary)
    plot_control(out_dir, summary)
    for problem in summary["bench_problems"]:
        print(f"[{name}] BENCH PROBLEM: {problem}", flush=True)
    return summary


def cmd_run(args) -> int:
    out_dir = RESULTS / f"{stamp()}-{args.scenario}"
    summary = run_one(args.scenario, out_dir)
    print()
    print(table([summary]))
    print(f"results: {out_dir}")
    return 1 if summary["bench_problems"] else 0


def cmd_suite(args) -> int:
    names = args.scenarios or BASELINES
    suite_dir = RESULTS / f"{stamp()}-suite"
    # A scenario named twice is run twice, each in its own directory.
    summaries, seen, failed = [], {}, []
    for name in names:
        seen[name] = seen.get(name, 0) + 1
        folder = name if seen[name] == 1 else f"{name}-{seen[name]}"
        try:
            summaries.append(run_one(name, suite_dir / folder))
        except (RuntimeError, subprocess.TimeoutExpired) as failure:
            # One scenario that cannot finish must not cost the others. Its
            # folder keeps whatever was recorded, without a summary.
            failed.append(f"{name}: {failure}")
            print(f"[{name}] FAILED: {failure}", flush=True)
            t.down()
    if not summaries:
        raise SystemExit("no scenario finished: " + "; ".join(failed))
    report = table(summaries)
    report += control_report([(s["description"], [s]) for s in summaries], suite_dir)
    report += resume_report([(s["description"], [s]) for s in summaries])
    report += versus_report([(s["description"], [s]) for s in summaries], suite_dir)
    report += tracking_report([(s["description"], [s]) for s in summaries], suite_dir)
    if failed:
        report += "\nDid not finish:\n" + "".join(f"- {line}\n" for line in failed)
    (suite_dir / "summary.md").write_text(report)
    (suite_dir / "summary.json").write_text(json.dumps(summaries, indent=2))
    plot_suite(summaries, suite_dir / "comparison.png")
    print()
    print(report)
    print(f"results: {suite_dir}")
    return 1 if any(s["bench_problems"] for s in summaries) else 0


def cmd_report(args) -> int:
    """Re-analyse existing raw results (no network needed): one run directory,
    or a suite directory containing several."""
    root = Path(args.directory)
    run_dirs = [root] if (root / "meta.json").exists() else sorted(
        (d for d in root.iterdir() if (d / "meta.json").exists()),
        key=lambda d: json.loads((d / "meta.json").read_text())["probe_start"],
    )
    if not run_dirs:
        raise SystemExit(f"no runs found in {root}")
    summaries = []
    for d in run_dirs:
        summary = summarize(d)
        (d / "summary.json").write_text(json.dumps(summary, indent=2))
        plot_run(d, summary)
        plot_tracking(d, summary)
        plot_control(d, summary)
        summaries.append(summary)
    report = table(summaries)
    report += control_report([(s["description"], [s]) for s in summaries], root)
    report += resume_report([(s["description"], [s]) for s in summaries])
    report += versus_report([(s["description"], [s]) for s in summaries], root)
    report += tracking_report([(s["description"], [s]) for s in summaries], root)
    if len(run_dirs) > 1:
        (root / "summary.md").write_text(report)
        (root / "summary.json").write_text(json.dumps(summaries, indent=2))
        plot_suite(summaries, root / "comparison.png")
    print(report)
    return 0


def cmd_compare(args) -> int:
    """Pool the runs in several result directories by scenario. One run says
    little on a noisy machine; repeats show how much of a difference is real."""
    by_name: dict[str, list[dict]] = {}
    excluded: list[str] = []
    for directory in args.directories:
        root = Path(directory)
        run_dirs = [root] if (root / "summary.json").exists() and (root / "meta.json").exists() \
            else sorted((d for d in root.iterdir() if (d / "meta.json").exists()),
                        key=lambda d: json.loads((d / "meta.json").read_text())["probe_start"])
        for d in run_dirs:
            summary = json.loads((d / "summary.json").read_text())
            if summary["bench_problems"]:
                # A run the bench itself distrusts must not shift a median.
                excluded.append(f"{d}: {'; '.join(summary['bench_problems'])}")
                continue
            by_name.setdefault(summary["scenario"], []).append(summary)
    if not by_name:
        raise SystemExit("no runs found")
    # Display in the order the scenarios are defined; ones no longer defined
    # follow, in the order they were first run.
    order = {name: i for i, name in enumerate(SCENARIOS)}
    names = sorted(by_name, key=lambda name: order.get(name, len(order)))
    groups = [(by_name[name][0]["description"], by_name[name]) for name in names]
    out_dir = RESULTS / f"{stamp()}-compare"
    out_dir.mkdir(parents=True, exist_ok=True)
    report = repeats_table(groups)
    report += control_report(groups, out_dir)
    report += resume_report(groups)
    report += versus_report(groups, out_dir)
    report += tracking_report(groups, out_dir)
    if excluded:
        report += "\nExcluded (bench problems):\n" + "".join(f"- {e}\n" for e in excluded)
    (out_dir / "summary.md").write_text(report)
    (out_dir / "summary.json").write_text(json.dumps(by_name, indent=2))
    plot_repeats(groups, out_dir / "comparison.png")
    print(report)
    print(f"results: {out_dir}")
    return 0


def cmd_check(_args) -> int:
    """Verify the emulated link behaves as configured before trusting results."""
    link = Link()
    checks: list[tuple[bool, str]] = []
    procs: list[subprocess.Popen] = []
    t.up(link)
    try:
        procs += start_servers()

        checks.append((t.offloads_off(), "segmentation offloads are off on every interface"))

        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "irtt.json"
            subprocess.run(probe_cmd(2, 20, out), check=True, capture_output=True)
            rtts = sorted(rt["delay"]["rtt"] / 1e6
                          for rt in json.loads(out.read_text())["round_trips"]
                          if rt.get("lost", "false") == "false")
        idle = percentile(rtts, 50)
        checks.append((link.rtt_ms - 0.5 <= idle <= link.rtt_ms + 2.0,
                       f"idle round trip is {idle:.2f} ms (configured {link.rtt_ms:g} ms)"))

        # Overload the link for 8 s and watch the bottleneck directly.
        load = subprocess.Popen(load_cmd(8, "cubic", None),
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        procs.append(load)
        time.sleep(3)
        a, ta = t.bottleneck_stats(), time.monotonic()
        peak = 0
        while time.monotonic() - ta < 4:
            peak = max(peak, t.bottleneck_stats()["backlog_bytes"])
            time.sleep(0.1)
        b, tb = t.bottleneck_stats(), time.monotonic()
        load.wait(timeout=10)

        wire_mbit = (b["sent_bytes"] - a["sent_bytes"]) * 8 / (tb - ta) / 1e6
        checks.append((abs(wire_mbit - link.rate_mbit) <= 0.03 * link.rate_mbit,
                       f"overloaded link carries {wire_mbit:.2f} Mbit/s "
                       f"(configured {link.rate_mbit:g}, tolerance 3%)"))
        checks.append((0.5 * link.queue_bytes <= peak <= link.queue_bytes,
                       f"queue peaks at {link.backlog_to_ms(peak):.0f} ms "
                       f"(limit {link.queue_ms:g} ms)"))
        checks.append((b["drops"] > 0, f"full queue drops packets ({b['drops']} dropped)"))
    finally:
        stop_all(procs)
        t.down()

    for ok, text in checks:
        print(f"{'PASS' if ok else 'FAIL'}  {text}")
    return 0 if all(ok for ok, _ in checks) else 1


def cmd_list(_args) -> int:
    for scn in SCENARIOS.values():
        print(f"{scn.name:19} {scn.description}")
    return 0


def cmd_up(_args) -> int:
    link = Link()
    t.up(link)
    print(f"network up: {link.rate_mbit:g} Mbit/s, {link.rtt_ms:g} ms round trip, "
          f"{link.queue_ms:g} ms queue. Client {t.CLIENT}, server {t.SERVER} ({t.SERVER_IP}).")
    return 0


def cmd_down(_args) -> int:
    t.down()
    return 0


def cmd_trace(args) -> int:
    """Write one run's controller decisions as a trace for the C++ replay test."""
    run_dir = Path(args.run_directory)
    meta = json.loads((run_dir / "meta.json").read_text())
    summary = json.loads((run_dir / "summary.json").read_text()) if (run_dir / "summary.json").is_file() else {}
    comment = (f"{meta['scenario']['description']} (bench scenario {meta['scenario']['name']}).\n"
               f"Recorded by netbench from {run_dir.name}'s telemetry; see bench/README.md.")
    if summary.get("bench_problems"):
        print("warning: this run was flagged: " + "; ".join(summary["bench_problems"]), file=sys.stderr)
    count = write_trace(run_dir / "telemetry.jsonl", Path(args.output), comment, args.seconds)
    print(f"{args.output}: {count} ticks")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(prog="netbench", description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("check").set_defaults(fn=cmd_check)
    sub.add_parser("list").set_defaults(fn=cmd_list)
    sub.add_parser("up").set_defaults(fn=cmd_up)
    sub.add_parser("down").set_defaults(fn=cmd_down)
    p = sub.add_parser("run")
    p.add_argument("scenario", choices=list(SCENARIOS))
    p.set_defaults(fn=cmd_run)
    p = sub.add_parser("suite")
    p.add_argument("scenarios", nargs="*", choices=list(SCENARIOS))
    p.set_defaults(fn=cmd_suite)
    p = sub.add_parser("report")
    p.add_argument("directory")
    p.set_defaults(fn=cmd_report)
    p = sub.add_parser("compare")
    p.add_argument("directories", nargs="+")
    p.set_defaults(fn=cmd_compare)
    p = sub.add_parser("trace")
    p.add_argument("run_directory")
    p.add_argument("output")
    p.add_argument("--seconds", type=float, default=None)
    p.set_defaults(fn=cmd_trace)
    args = parser.parse_args()

    if args.command not in ("list", "report", "compare", "trace"):
        t.require_root()
    return args.fn(args)


if __name__ == "__main__":
    sys.exit(main())
