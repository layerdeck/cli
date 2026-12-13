"""Writes the goldens of `layerdeck ams` from the frozen bridge reference
(parity/reference/bridge, Python 1.6.13 at material 94ad47cc).
parity/golden.sh runs it after preview.py.

testdata/ams/push.json holds the cases of PUSH: reports merged one by one
into an AmsState, the slots the server answered, and --push-k. For each,
testdata/golden/ams/push.json records what pushes_for writes, as [slot,
command] pairs. testdata/golden/ams/refusals.json records what
report_refusals says for each reply of REPLIES ("" for nothing).

testdata/golden/ams/redact.json is redact() of testdata/ams/redact_in.json,
a hand-made capture, with REDACT's serial, address and access code.
testdata/ams/replay_<case>.json are captures made from the load cases of
testdata/bridge (the first report is the full one, each next one a change
STEP seconds and a quarter later); testdata/golden/ams/replay_<case>.json
is what replay_loads finds in each.
"""

import contextlib
import copy
import io
import json
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path[:0] = [str(ROOT / "parity" / "reference" / "bridge")]

import layerdeck_ams as ams  # noqa: E402

FULL = json.loads((ROOT / "testdata" / "bridge" / "ams2pro_pushall.json").read_text())


def tray(unit, tray_id, **fields):
    """A report that changes one AMS tray."""
    return {"print": {"ams": {"ams": [{"id": str(unit), "tray": [{"id": str(tray_id), **fields}]}]}}}


def state(gcode_state):
    return {"print": {"gcode_state": gcode_state}}


def slot(index, by, **push):
    return {"slot_index": index, "assigned_by": by, "status": "assigned", "push": push}


ORANGE = {"colour_hex": "#ff8800", "material": "PLA", "filament_id": "GFA00", "nozzle_temp_min": 190,
          "nozzle_temp_max": 230, "k_value": 0.025}  # fmt: skip

PUSH = [
    ("a_person_chose", [FULL], [slot(1, "user", **ORANGE)], False),
    ("with_k", [FULL], [slot(1, "user", **ORANGE)], True),
    ("a_tag_chose", [FULL], [slot(1, "tag", **ORANGE)], False),
    ("matched_automatically", [FULL], [slot(1, "auto", **ORANGE)], True),
    ("no_push", [FULL], [{"slot_index": 1, "assigned_by": "user", "push": {}}, {"slot_index": 1, "assigned_by": "user"}], True),
    ("rfid_tray", [FULL], [slot(0, "user", **ORANGE)], True),
    ("rfid_ht_tray", [FULL], [slot(16, "user", **ORANGE)], True),
    ("external_holder", [FULL], [slot(254, "user", **ORANGE), slot(255, "user", **ORANGE)], True),
    ("printing", [FULL, state("RUNNING")], [slot(1, "user", **ORANGE)], True),
    ("preparing_lower_case", [FULL, state("prepare")], [slot(1, "user", **ORANGE)], False),
    ("finished", [FULL, state("FINISH")], [slot(1, "user", **ORANGE)], True),
    ("failed", [FULL, state("FAILED")], [slot(1, "user", **ORANGE)], False),
    ("idle_lower_case", [FULL, state("idle")], [slot(1, "user", **ORANGE)], False),
    ("already_matches", [FULL], [slot(1, "user", material="PETG")], False),
    ("lower_case_tray_colour", [FULL, tray(0, 1, tray_color="00ae42ff")], [slot(1, "user", material="PETG")], False),
    ("one_temperature", [FULL, tray(0, 1, nozzle_temp_min="220", nozzle_temp_max="250")],
     [slot(1, "user", colour_hex="112233", nozzle_temp_min=200, nozzle_temp_max=None)], False),
    ("float_temperatures_match", [FULL, tray(0, 1, nozzle_temp_min="220", nozzle_temp_max="250")],
     [slot(1, "user", nozzle_temp_min=220.0, nozzle_temp_max=250.0)], False),
    ("no_material_anywhere", [FULL], [slot(3, "user", colour_hex="#00FF00")], False),
    ("material_without_colour", [FULL], [slot(3, "user", material="PLA")], False),
    ("ht_without_tag", [FULL, tray(128, 0, tray_uuid="00000000000000000000000000000000", k="0.030")],
     [slot(16, "user", material="PA", k_value=0.02)], True),
    ("k_already_set", [FULL, tray(0, 1, k="0.0250")], [slot(1, "user", material="PETG", k_value=0.0252)], True),
    ("k_out_of_range", [FULL], [slot(1, "user", material="PETG", k_value=0.3), slot(1, "user", material="PETG", k_value=0)], True),
    ("k_as_text", [FULL], [slot(1, "user", material="PETG", k_value="0.04")], True),
    ("k_rounded", [FULL], [slot(1, "user", material="PETG", k_value=0.123456)], True),
    ("second_unit", [FULL, {"print": {"ams": {"ams": [{"id": "1", "tray": [{"id": "2", "tray_type": "ABS"}]}]}}}],
     [slot(6, "user", colour_hex="abcdef", material="ABS", k_value=0.05)], True),
]

REPLIES = [
    {"print": {"command": "ams_filament_setting", "result": "success"}},
    {"print": {"command": "ams_filament_setting", "result": "SUCCESS", "reason": "x"}},
    {"print": {"command": "ams_filament_setting"}},
    {"print": {"command": "ams_filament_setting", "result": "fail", "reason": "not allowed"}},
    {"print": {"command": "extrusion_cali_set", "result": "failed", "reason": ""}},
    {"print": {"command": "extrusion_cali_set", "result": None}},
    {"print": {"command": "extrusion_cali_set", "result": 1}},
    {"print": {"command": "push_status", "result": "fail"}},
    {"print": "x"},
    {"info": {"command": "get_version"}},
]


REDACT = {"serial": "01P00A391800123", "ips": ["192.168.1.50"], "access_code": "28461937"}

REPLAYS = ["load_idle", "load_swap", "load_job_claims", "load_unload_load", "load_external_and_ht",
           "load_mid_change", "load_snow", "load_repeated", "load_without_stage"]  # fmt: skip


def capture_of(case):
    data = json.loads((ROOT / "testdata" / "bridge" / f"{case}.json").read_text())
    reports, step = data["reports"], data["step_seconds"]
    return {
        "format": ams.CAPTURE_FORMAT,
        "version": 1,
        "seconds": 60,
        "pushall": reports[0],
        "get_version": None,
        "deltas": [{"t": step * n + 0.25, "message": msg} for n, msg in enumerate(reports[1:], 1)],
    }


def pushes(reports, slots, push_k):
    st = ams.AmsState()
    for msg in reports:
        st.apply(copy.deepcopy(msg))
    return ams.pushes_for(st, copy.deepcopy(slots), push_k)


def refusal(msg):
    err = io.StringIO()
    with contextlib.redirect_stderr(err):
        ams.report_refusals(copy.deepcopy(msg))
    return err.getvalue().rstrip("\n")


def write(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=1, sort_keys=True) + "\n")


def main():
    cases = [{"name": n, "reports": r, "slots": s, "push_k": k} for n, r, s, k in PUSH]
    write(ROOT / "testdata" / "ams" / "push.json", cases)
    write(ROOT / "testdata" / "ams" / "replies.json", REPLIES)
    golden = ROOT / "testdata" / "golden" / "ams"
    write(golden / "push.json", [{"name": n, "pushes": pushes(r, s, k)} for n, r, s, k in PUSH])
    write(golden / "refusals.json", [refusal(m) for m in REPLIES])
    raw = json.loads((ROOT / "testdata" / "ams" / "redact_in.json").read_text())
    write(golden / "redact.json", {"case": REDACT, "redacted": ams.redact(raw, **REDACT)})
    for old in (ROOT / "testdata" / "ams").glob("replay_*.json"):
        old.unlink()
    for case in REPLAYS:
        capture = capture_of(case)
        write(ROOT / "testdata" / "ams" / f"replay_{case}.json", capture)
        write(golden / f"replay_{case}.json", ams.replay_loads(copy.deepcopy(capture)))


if __name__ == "__main__":
    main()
