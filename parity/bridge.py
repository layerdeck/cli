"""Writes testdata/golden/bridge/<case>.json from the frozen bridge
reference (parity/reference/bridge, Python 1.6.13 at material 94ad47cc).
parity/golden.sh runs it last.

Each case in testdata/bridge is a report, or a list of reports, as the
printer sends them, or {"step_seconds": N, "reports": [...]}. They are
merged one by one into an AmsState and a LoadDetector, and after each the
golden records what the bridge would send: the print events PrintTracker
adds (POST .../print-events), the progress body (PUT .../progress, before
ProgressReporter's pacing, which has its own tests), the tray report
(POST .../ams) without its "bridge" and "observed_at", which say who sent
it and when, and the filament loads that settled (POST .../filament-loads):
the ones the report itself settled, and the ones the bridge's loop settles
by ticking until the next report, which it sees at the same time as that
report. Report n is seen at BASE + N * n seconds (N is 30 unless the case
says), so the times never change.
"""

import json
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path[:0] = [str(ROOT / "parity" / "reference" / "bridge")]

import layerdeck_ams as ams  # noqa: E402

BASE = 1764500000
MODEL = ams.DEFAULT_AMS_MODEL


def run(reports, step):
    state = ams.AmsState()
    tracker = ams.PrintTracker()
    loads = ams.LoadDetector()
    steps = []
    for n, msg in enumerate(reports):
        now = BASE + step * n
        state.apply(msg)
        settled = loads.observe(msg, state, now=now)
        events = tracker.observe(state, now=now)
        settled += loads.tick(now + step, state)
        report = state.report(MODEL)
        steps.append(
            {
                "events": events,
                "progress": ams.progress_body(state.job),
                "complete": report["complete"],
                "trays": report["trays"],
                "loads": settled,
            }
        )
    return steps


def main():
    out = ROOT / "testdata" / "golden" / "bridge"
    out.mkdir(parents=True, exist_ok=True)
    for case in sorted((ROOT / "testdata" / "bridge").glob("*.json")):
        reports, step = json.loads(case.read_text()), 30
        if isinstance(reports, dict) and "reports" in reports:
            reports, step = reports["reports"], reports["step_seconds"]
        elif isinstance(reports, dict):
            reports = [reports]
        steps = run(reports, step)
        (out / case.name).write_text(json.dumps({"steps": steps}, indent=1, sort_keys=True) + "\n")


if __name__ == "__main__":
    main()
