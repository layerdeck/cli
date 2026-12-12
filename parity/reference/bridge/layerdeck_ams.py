#!/usr/bin/env python3
"""layerdeck_ams.py — sync a Bambu Lab AMS with your Layerdeck spools.

Reads what each AMS tray holds from the printer over the local network (MQTT
over TLS, port 8883, the same channel Bambu Studio uses in LAN mode) and posts
it to your Layerdeck server. The server works out which spool sits in which
tray: by the spool's RFID, by an NFC tag you linked, by the tray still holding
what it held, or, when exactly one of your spools fits the tray's material and
colour, automatically (undo it on the printer page). Anything else waits for
you to pick the spool, on the printer page or here with --ask.

Built for the AMS 2 Pro; the AMS, AMS Lite and AMS HT report the same way.
Without --push it only reads: the printer is sent "get_version" and
"pushall" and nothing else.

Python 3.8+, standard library only. Keep it next to layerdeck_print.py: it
shares that script's config file and account link.

Usage:
    layerdeck_ams.py --serial 01P00A000000000 --printer-ip 192.168.1.50 \\
                     --printer-id <uuid of the printer on Layerdeck>    # once, saved
    layerdeck_ams.py                  # sync every configured printer once
    layerdeck_ams.py --ask            # ... and pick spools for unknown trays
    layerdeck_ams.py --watch          # stay connected, sync on every tray change,
                                      # and report each print's start and end
    layerdeck_ams.py --push           # also set each tray to its spool's filament
    layerdeck_ams.py --dry-run        # print what would be sent, send nothing
    layerdeck_ams.py --from-file r.json --serial SN   # a saved report instead
    layerdeck_ams.py --serial SN --capture r.json     # record a redacted report to share
    layerdeck_ams.py --serial SN --capture r.json --capture-seconds 300   # ... while you load a spool
    layerdeck_ams.py --replay-loads r.json            # the filament loads a capture holds
    layerdeck_ams.py --serial SN --preview-test p.png # read the job's plate image, save it, send nothing
    layerdeck_ams.py service install --serial SN      # run --watch in the background
    layerdeck_ams.py setup            # set up every printer on your account, once each
    layerdeck_ams.py --all --watch    # follow every printer on your account as it changes
    layerdeck_ams.py service install --all --now      # ... in the background

With --watch the bridge also reads each job's plate image from the printer
(the .gcode.3mf on its storage, over FTPS on port 990 with the same access
code and pinned certificate) and sends it as the print's preview, once per
job. --no-preview, or "ams_preview": false in the config, turns that off.

The LAN access code (printer screen: Settings → Network / WLAN) is asked for
once and saved in the config, which is private to your user (mode 600), or
read from $LAYERDECK_ACCESS_CODE when one --serial is given. It is never
printed or logged.
"""

from __future__ import annotations

import argparse
import base64
import datetime
import errno
import ftplib
import getpass
import hashlib
import html
import io
import ipaddress
import json
import logging
import os
import pathlib
import plistlib
import re
import select
import shlex
import shutil
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import uuid
import xml.etree.ElementTree as ET
import zipfile

# Next to layerdeck_print.py as plain files; inside layerdeck.pyz the archive
# is already on sys.path and this adds nothing harmful.
sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import layerdeck_print as ld  # noqa: E402 — the sibling script, found through the path above

# Dotted integers. /downloads/versions.json lists the version the site serves;
# a running script compares it with this one. Raise it with every change.
VERSION = "1.6.13"
# One id per process, sent with every report: the site counts the bridges that
# watch a printer, and every thread of --all is the same bridge.
INSTANCE = uuid.uuid4().hex[:12]
MQTT_PORT = 8883
MQTT_USER = "bblp"  # fixed by Bambu for LAN access
CONNECT_TIMEOUT = 20  # seconds for the handshake and the first full report
KEEPALIVE = 60  # seconds; a PINGREQ goes out at half of it
MAX_PACKET = 1 << 20  # a full report is tens of KiB; anything near this is hostile
DEBOUNCE = 20  # seconds of quiet after a tray change before syncing: loading a spool flaps for 5–15 s
RESNAPSHOT = 3600  # seconds between fresh pushall snapshots under --watch
HEARTBEAT = 300  # seconds between syncs without a change, to pick up choices made on the web
MAX_BACKOFF = 300
SLOTS_PER_UNIT = 4
MAX_UNITS = 4  # chained AMS units 0–3
HT_UNIT_BASE = 128  # an AMS HT reports unit ids 128 and up
HT_UNITS = 8
HT_SLOT_BASE = 16  # HT trays follow the four 4-slot units: flat slots 16–23
# The external spool holders keep Bambu's own tray ids as their flat slots:
# `vt_tray` (id 254) on single-nozzle printers, `vir_slot` 254 and 255 on the
# dual-nozzle H2D. Which H2D side each id is has not been verified.
EXTERNAL_SLOTS = (254, 255)
DEFAULT_AMS_MODEL = "AMS 2 Pro"
IDLE_STATES = {"IDLE", "FINISH", "FAILED"}  # gcode_state values in which writing a tray is safe
# The print job fields of push_status the lifecycle follows (names as
# ha-bambulab reads them).
JOB_KEYS = (
    "gcode_state",
    "task_id",
    "subtask_name",
    "gcode_file",
    "gcode_start_time",
    "mc_percent",
    "layer_num",
    "total_layer_num",
    "mc_remaining_time",
    "print_error",
    "mapping",
    "ams_mapping",
)
ACTIVE_STATES = {"PREPARE", "RUNNING", "PAUSE"}  # a job is on the printer
# The longest run a start estimated from progress may imply; a longer one is
# taken as bad data and the job dated from when the bridge saw it.
MAX_JOB_ESTIMATE = 7 * 24 * 3600
END_STATES = {"FINISH", "FAILED"}
CANCELLED_PRINT_ERROR = 50348044  # 0x0300400C: a person stopped the job (ha-bambulab)
UNUSED_FILAMENT = 0xFFFF  # print.mapping: a project filament the plate does not use
NO_TRAY = 255  # ams.tray_now: nothing is loaded into the nozzle
MAX_TRAYS_USED = 64  # the server's limit on trays_used
MAX_REMEMBERED_JOBS = 50
PUSH_ASSIGNERS = {"user", "tag"}  # only a person's choice is written to the printer
MAX_K = 0.2

# Firmware module name prefixes from get_version, as ha-bambulab reads them.
MODULE_MODELS = {"ams": "AMS", "ams_f1": "AMS Lite", "n3f": "AMS 2 Pro", "n3s": "AMS HT"}

log = logging.getLogger("layerdeck.ams")


class ProtocolError(ValueError):
    """The printer, or whatever answers in its place, sent something malformed."""


class CertificateMismatch(ConnectionError):
    pass


class CertificateNotTrusted(ConnectionError):
    pass


# --- slots -------------------------------------------------------------------


def flat_slot(unit_id: int, tray_id: int) -> int | None:
    """The flat slot Layerdeck stores: four per AMS unit in id order, then one
    per AMS HT. None for an id no AMS uses."""
    if HT_UNIT_BASE <= unit_id < HT_UNIT_BASE + HT_UNITS and tray_id == 0:
        return HT_SLOT_BASE + unit_id - HT_UNIT_BASE
    if 0 <= unit_id < MAX_UNITS and 0 <= tray_id < SLOTS_PER_UNIT:
        return unit_id * SLOTS_PER_UNIT + tray_id
    return None


def unit_and_tray(slot: int) -> tuple[int, int]:
    """The inverse of flat_slot, for writing to a tray."""
    if slot >= HT_SLOT_BASE:
        return HT_UNIT_BASE + slot - HT_SLOT_BASE, 0
    return slot // SLOTS_PER_UNIT, slot % SLOTS_PER_UNIT


def models_from_version(info: dict) -> dict[int, str]:
    """Map AMS unit id to model from a get_version reply: module names such as
    "n3f/0" (AMS 2 Pro, unit 0) or "n3s/128" (AMS HT, unit 128)."""
    out: dict[int, str] = {}
    for module in info.get("module") or []:
        if not isinstance(module, dict):
            continue
        prefix, _, index = str(module.get("name", "")).partition("/")
        model = MODULE_MODELS.get(prefix)
        if model and index.isdigit():
            out[int(index)] = model
    return out


def _int(value, default: int | None = None) -> int | None:
    try:
        return int(value)
    except (TypeError, ValueError):
        return default


def _hex_int(value) -> int | None:
    if isinstance(value, int):
        return value
    try:
        return int(str(value), 16)
    except (TypeError, ValueError):
        return None


def _nonzero(value) -> bool:
    return bool(str(value or "").strip("0 "))


# --- merged AMS state ----------------------------------------------------------


class AmsState:
    """The printer's AMS as the bridge knows it: a full snapshot from pushall,
    with every later partial push_status merged in field by field. A missing
    field in a delta means "unchanged", never "empty"."""

    def __init__(self):
        self.units: dict[int, dict] = {}  # unit id -> unit fields without "tray"
        self.trays: dict[tuple[int, int], dict] = {}  # (unit, tray) -> tray fields
        self.exist_bits: int | None = None
        self.models: dict[int, str] = {}
        self.gcode_state = ""
        self.job: dict = {}  # the print job fields of push_status, merged like the trays
        self.complete = False
        self.changed_at: float | None = None  # monotonic time of the last tray change
        # When this state was true: now for a live connection, the file's time
        # for a saved report. The server refuses a report older than one it has.
        self.observed_at: datetime.datetime | None = None
        self.emptied: set[int] = set()  # slots seen empty since the last sync
        self.external: dict[int, dict] = {}  # external holder slot (254, 255) -> tray fields

    def apply(self, msg: dict) -> bool:
        """Merge one report. Returns True when what a tray holds changed."""
        if not isinstance(msg, dict):
            return False
        info = msg.get("info")
        if isinstance(info, dict) and info.get("command") == "get_version":
            self.models.update(models_from_version(info))
        pr = msg.get("print")
        if not isinstance(pr, dict):
            return False
        if isinstance(pr.get("gcode_state"), str):
            self.gcode_state = pr["gcode_state"]
        previous = job_key(self.job)
        self.job.update({k: pr[k] for k in JOB_KEYS if k in pr})
        if job_key(self.job) != previous:
            # A new job: the last job's progress is not this one's.
            for k in ("layer_num", "mc_percent", "total_layer_num", "mc_remaining_time"):
                if k not in pr:
                    self.job.pop(k, None)
        before = self.snapshot_key()
        self._merge_external(pr)
        ams = pr.get("ams")
        if isinstance(ams, dict):
            if "tray_now" in ams:
                # The tray feeding the nozzle: the printer's, not the job's, so
                # a new job keeps it until the printer says otherwise.
                self.job["tray_now"] = ams["tray_now"]
            self._merge_ams(ams)
        after = self.snapshot_key()
        if after != before:
            for slot, state in self.tray_states().items():
                if state == "empty":
                    self.emptied.add(slot)
            self.changed_at = time.monotonic()
            return True
        return False

    def _merge_ams(self, ams: dict) -> None:
        bits = _hex_int(ams.get("tray_exist_bits")) if "tray_exist_bits" in ams else None
        if bits is not None:
            self.exist_bits = bits
        units = ams.get("ams")
        if isinstance(units, list):
            if not self.complete and self._is_full(units, ams):
                self.complete = True
            for unit in units:
                self._merge_unit(unit)

    def _merge_external(self, pr: dict) -> None:
        """The external holders: `vt_tray` (one object, id 254) and, on newer
        and dual-nozzle firmware, the `vir_slot` list. A delta carries only
        the fields that changed, as for AMS trays."""
        entries = (
            [e for e in pr.get("vir_slot") or [] if isinstance(e, dict)] if isinstance(pr.get("vir_slot"), list) else []
        )
        if isinstance(pr.get("vt_tray"), dict):
            entries.append({"id": EXTERNAL_SLOTS[0], **pr["vt_tray"]})
        for tray in entries:
            slot = _int(tray.get("id"))
            if slot in EXTERNAL_SLOTS:
                self._merge_tray(self.external.setdefault(slot, {}), tray)

    @staticmethod
    def _is_full(units: list, ams: dict) -> bool:
        """A full report, as a pushall reply is: presence bits, and every unit
        listing its trays with their filament fields (or bare, when empty). A
        delta carries only the keys that changed, so it never passes."""
        if "tray_exist_bits" not in ams or not units:
            return False
        for unit in units:
            if not isinstance(unit, dict) or not isinstance(unit.get("tray"), list) or not unit["tray"]:
                return False
            for tray in unit["tray"]:
                if not isinstance(tray, dict) or not (set(tray) <= {"id", "state"} or "tray_type" in tray):
                    return False
        return True

    @staticmethod
    def _merge_tray(current: dict, update: dict) -> None:
        # A partial delta can describe a different filament without sending
        # its K. Never offer the previous filament's calibration for this one.
        identity = ("tray_type", "tray_color", "tray_info_idx", "tray_uuid", "tag_uid")
        if any(k in update and current.get(k) != update[k] for k in identity):
            current.pop("k", None)
        current.update(update)

    def _merge_unit(self, unit) -> None:
        if not isinstance(unit, dict):
            return
        unit_id = _int(unit.get("id"))
        if unit_id is None:
            return
        fields = self.units.setdefault(unit_id, {})
        fields.update({k: v for k, v in unit.items() if k != "tray"})
        for tray in unit.get("tray") or []:
            if not isinstance(tray, dict):
                continue
            tray_id = _int(tray.get("id"))
            if tray_id is None or flat_slot(unit_id, tray_id) is None:
                continue
            key = (unit_id, tray_id)
            if set(tray) <= {"id", "state"}:
                # Metadata only: the tray was emptied (ha-bambulab reads it so),
                # even before the presence bits catch up.
                self.trays[key] = {"id": tray.get("id"), "_emptied": True}
            else:
                merged = self.trays.setdefault(key, {})
                merged.pop("_emptied", None)
                self._merge_tray(merged, tray)

    def tray_states(self) -> dict[int, str]:
        out = {}
        for (unit_id, tray_id), tray in self.trays.items():
            slot = flat_slot(unit_id, tray_id)
            if slot is not None:
                out[slot] = self._state(unit_id, tray_id, tray)
        for slot, tray in self.external.items():
            # The holder has no sensor: blank filament fields mean nothing is
            # mounted (ha-bambulab reads it so). Never "unidentified".
            has_meta = bool(str(tray.get("tray_type") or "").strip()) or bool(tray.get("tray_info_idx"))
            out[slot] = "loaded" if has_meta else "empty"
        return out

    def _state(self, unit_id: int, tray_id: int, tray: dict) -> str:
        has_meta = bool(str(tray.get("tray_type") or "").strip()) or bool(tray.get("tray_info_idx"))
        has_tag = _nonzero(tray.get("tray_uuid")) or _nonzero(tray.get("tag_uid"))
        present = None
        if self.exist_bits is not None and unit_id < MAX_UNITS:
            present = bool(self.exist_bits >> (unit_id * SLOTS_PER_UNIT + tray_id) & 1)
        if present is False or tray.get("_emptied"):
            return "empty"
        if has_meta or has_tag:
            return "loaded"
        return "unidentified" if present else "empty"

    def snapshot_key(self) -> str:
        keys = ("tray_type", "tray_sub_brands", "tray_color", "tray_info_idx", "tray_uuid", "tag_uid", "k")
        flat = {f"{u}/{t}": [tray.get(k) for k in keys] for (u, t), tray in sorted(self.trays.items())}
        flat.update({f"ext/{s}": [tray.get(k) for k in keys] for s, tray in sorted(self.external.items())})
        return json.dumps([flat, self.exist_bits], sort_keys=True, default=str)

    def model_of(self, unit_id: int, default_model: str) -> str:
        if unit_id in self.models:
            return self.models[unit_id]
        return "AMS HT" if unit_id >= HT_UNIT_BASE else default_model

    def report(self, default_model: str) -> dict:
        """The body for POST /v1/printers/{id}/ams."""
        states = self.tray_states()
        trays = []
        sources = [
            (flat_slot(u, t), self.model_of(u, default_model), tray) for (u, t), tray in sorted(self.trays.items())
        ]
        # An external holder is not an AMS unit: no model, same tray fields.
        sources += [(slot, "", tray) for slot, tray in sorted(self.external.items())]
        for slot, model, tray in sources:
            if slot is None:
                continue
            entry = {
                "slot": slot,
                "ams_model": model,
                "state": states[slot],
                "reloaded": slot in self.emptied and states[slot] != "empty",
            }
            if states[slot] == "loaded":
                entry.update(
                    {
                        "material": str(tray.get("tray_type") or "").strip(),
                        "name": str(tray.get("tray_sub_brands") or "").strip(),
                        "colour_hex": str(tray.get("tray_color") or "").strip(),
                        "filament_id": str(tray.get("tray_info_idx") or "").strip(),
                        "tray_uuid": str(tray.get("tray_uuid") or "").strip(),
                        "tag_uid": str(tray.get("tag_uid") or "").strip(),
                    }
                )
                try:
                    k = float(tray.get("k"))
                except (ValueError, TypeError):
                    k = 0
                if 0 < k <= MAX_K:
                    entry["k_value"] = k
                remain = _int(tray.get("remain"))
                if remain is not None and 0 <= remain <= 100:
                    entry["remain_pct"] = remain
            trays.append(entry)
        body = {"complete": self.complete, "trays": trays, "bridge": {"instance": INSTANCE, "host": ld.host_label()}}
        observed = self.observed_at or datetime.datetime.now(datetime.timezone.utc)
        body["observed_at"] = observed.strftime("%Y-%m-%dT%H:%M:%SZ")
        return body

    def tray(self, slot: int) -> dict:
        if slot in EXTERNAL_SLOTS:
            return self.external.get(slot, {})
        return self.trays.get(unit_and_tray(slot), {})

    def synced(self) -> None:
        self.emptied.clear()


def trays_from_report(report: dict, models: dict[int, str], default_model: str) -> list[dict]:
    """The trays of one saved full report, as the server takes them."""
    state = AmsState()
    state.models.update(models)
    state.apply(report)
    return state.report(default_model)["trays"]


# --- print lifecycle -----------------------------------------------------------
# docs/contracts/print-events.md. The printer reports the job it runs in the
# same push_status as the AMS; the bridge reports its start and its end, and
# which AMS tray feeds each of the slicer's filaments.


def mapping_slot(value) -> int | None:
    """One print.mapping entry (newer firmware), ams_id << 8 | tray, as the
    flat slot. None for an unused filament (0xFFFF). The external spools are
    units 254 and 255, which keep those ids as their slots (EXTERNAL_SLOTS)."""
    v = _int(value)
    if v is None or v < 0 or v == UNUSED_FILAMENT:
        return None
    if v >> 8 in EXTERNAL_SLOTS:
        return v >> 8
    return flat_slot(v >> 8, v & 0xFF)


def ams_mapping_slot(value) -> int | None:
    """One ams_mapping entry (older firmware, sent once as a job starts): a flat
    tray index already. A touchscreen-started job reports an AMS HT as
    unit * 4 (unit 129 -> 516), which ha-bambulab folds back to 16 + n."""
    v = _int(value)
    if v is None or v < 0:
        return None
    if v in EXTERNAL_SLOTS:
        return v
    unit, tray = divmod(v, SLOTS_PER_UNIT)
    if tray == 0 and HT_UNIT_BASE <= unit < HT_UNIT_BASE + HT_UNITS:
        return HT_SLOT_BASE + unit - HT_UNIT_BASE
    if 0 <= v < HT_SLOT_BASE + HT_UNITS:
        return v
    return None


def tray_now_slot(value) -> int | None:
    """ams.tray_now, the tray feeding the nozzle, as the flat slot. It is a flat
    tray index like ams_mapping (ha-bambulab reads it so; not verified on a
    P2S); 254 is the external spool, 255 no tray (None)."""
    v = _int(value)
    if v is None or v == NO_TRAY:
        return None
    return ams_mapping_slot(v)


def decode_mapping(job: dict) -> list[int | None] | None:
    """Filament index -> flat slot, from print.mapping when the firmware sends
    it, else from ams_mapping. None when the printer said neither."""
    mapping = job.get("mapping")
    if isinstance(mapping, list) and mapping:
        return [mapping_slot(v) for v in mapping]
    legacy = job.get("ams_mapping")
    if isinstance(legacy, list) and legacy:
        return [ams_mapping_slot(v) for v in legacy]
    return None


def job_key(job: dict) -> str | None:
    """What identifies the job: its task_id. A job started from the printer's
    storage in LAN mode may carry task_id "0" or none (not verified on
    hardware); then its start time stands in. None when neither is known."""
    task = str(job.get("task_id") or "").strip()
    if task and task != "0":
        return task[:64]
    started = printer_start_time(job)
    if started is not None:
        return f"local-{started}"[:64]
    return None


def printer_start_time(job: dict) -> int | None:
    """The job's start as the printer reports it (gcode_start_time, Unix
    seconds), or None when it is missing or not a plausible time. A P2S
    (firmware 20009) sends no gcode_start_time at all."""
    started = _int(str(job.get("gcode_start_time") or "").strip())
    if started is None or started <= 1_000_000_000:
        return None
    return started


def job_start_time(job: dict, now: float) -> int:
    """When a job the bridge has just picked up began.

    The printer's gcode_start_time when it sends a plausible one. Without it,
    a job first seen while preparing or at 0 % starts now: the bridge sees it
    begin. A job first seen already under way (RUNNING or PAUSE, 1-99 %, minutes
    left known; the bridge started or reconnected mid-print) is dated back by
    the time it has already run. Bambu's mc_percent tracks time more than
    layers, so elapsed ~ remaining * percent / (100 - percent). It is an
    estimate, kept only when it falls in the past and within MAX_JOB_ESTIMATE;
    the server's match to the slicer's print allows for some error."""
    started = printer_start_time(job)
    if started is not None:
        return started
    now_s = int(now)
    gstate = str(job.get("gcode_state") or "").upper()
    percent = _int(job.get("mc_percent"))
    remaining = _int(job.get("mc_remaining_time"))  # minutes
    if gstate not in ("RUNNING", "PAUSE") or percent is None or remaining is None:
        return now_s
    if not 1 <= percent <= 99 or remaining < 0:
        return now_s
    elapsed = round(remaining * 60 * percent / (100 - percent))
    if elapsed <= 0 or elapsed > MAX_JOB_ESTIMATE:
        return now_s
    return now_s - elapsed


def _utc(ts: float) -> str:
    return datetime.datetime.fromtimestamp(ts, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


class PrintTracker:
    """Follows the job on the printer across reconnects and reports each
    start and end once. It lives on the Bridge, not in AmsState, which a
    reconnect replaces: a job that ended while the bridge was away is reported
    from the first snapshot after it. The server is idempotent too, on
    (printer, task_id, state)."""

    def __init__(self):
        self.active: dict | None = None  # the job seen running: key, started_at, layer, cancelled, mapping
        self.reported: dict[str, set[str]] = {}  # job key -> "started" / "ended"
        self.pending: list[dict] = []  # events not yet delivered

    def _mark(self, key: str, what: str) -> bool:
        """True the first time; remembers the last MAX_REMEMBERED_JOBS jobs."""
        seen = self.reported.setdefault(key, set())
        if what in seen:
            return False
        seen.add(what)
        while len(self.reported) > MAX_REMEMBERED_JOBS:
            self.reported.pop(next(iter(self.reported)))
        return True

    def observe(self, state: AmsState, now: float | None = None) -> list[dict]:
        """Read the merged job fields; returns the events this change adds
        (also queued on pending)."""
        now = time.time() if now is None else now
        job = state.job
        gstate = str(job.get("gcode_state") or "").upper()
        key = job_key(job)
        events: list[dict] = []
        if gstate in ACTIVE_STATES and key:
            if self.active is None or self.active["key"] != key:
                self.active = {
                    "key": key,
                    "started_at": job_start_time(job, now),
                    "cancelled": False,
                    "layer": None,
                    "percent": None,
                    "mapping": None,
                    "trays": [],
                }
            self._follow(job, running=gstate == "RUNNING")
            if self._mark(key, "started"):
                events.append(self._event("started", job, now))
        elif gstate in END_STATES and self.active is not None and self.active["key"] in (key, None):
            self._follow(job, running=False)
            if job.get("print_error") == CANCELLED_PRINT_ERROR:
                self.active["cancelled"] = True
            if self._mark(self.active["key"], "ended"):
                if gstate == "FINISH":
                    outcome = "completed"
                else:
                    outcome = "cancelled" if self.active["cancelled"] else "failed"
                events.append(self._event(outcome, job, now))
            self.active = None
            # Older firmware sends ams_mapping once, as a job starts; it must not
            # be read as the next job's.
            job.pop("ams_mapping", None)
        elif gstate == "IDLE" and self.active is not None:
            # Back to idle without FINISH or FAILED (a power cycle, a job never
            # seen ending): its outcome is unknown, so nothing is reported.
            log.warning("print job %s ended without a result; not reported", self.active["key"])
            self.active = None
        self.pending.extend(events)
        return events

    def _follow(self, job: dict, running: bool) -> None:
        if self.active is None:
            return
        # Layer and progress are recorded only while RUNNING, and the last value
        # seen is kept: while running they only grow, and an end message may
        # reset them to 0, so its values are not recorded.
        if running:
            layer = _int(job.get("layer_num"))
            if layer is not None and layer >= 0:
                self.active["layer"] = layer
            percent = _int(job.get("mc_percent"))
            if percent is not None and 0 <= percent <= 100:
                self.active["percent"] = percent
            # Every tray fed from while running, first use first: the fallback
            # for firmware that sends no mapping. Not while preparing, when the
            # printer may still hold the last job's filament.
            tray = tray_now_slot(job.get("tray_now"))
            trays = self.active.setdefault("trays", [])
            if tray is not None and tray not in trays and len(trays) < MAX_TRAYS_USED:
                trays.append(tray)
        if job.get("print_error") == CANCELLED_PRINT_ERROR:
            self.active["cancelled"] = True
        mapping = decode_mapping(job)
        if mapping is not None:
            self.active["mapping"] = mapping

    def _event(self, state: str, job: dict, now: float) -> dict:
        active = self.active or {}
        body = {
            "state": state,
            "task_id": active.get("key"),
            "subtask_name": str(job.get("subtask_name") or "")[:255],
            "gcode_file": str(job.get("gcode_file") or "")[:512],
            "started_at": _utc(active.get("started_at") or now),
        }
        if state != "started":
            body["ended_at"] = _utc(now)
        if state in ("failed", "cancelled"):
            if active.get("layer") is not None:
                body["failure_layer"] = active["layer"]
            if active.get("percent") is not None:
                body["failure_percent"] = active["percent"]
        error = _int(job.get("print_error"))
        if state == "failed" and error:
            body["print_error"] = error
        if active.get("mapping") is not None:
            body["mapping"] = active["mapping"][:64]
        if active.get("trays"):
            body["trays_used"] = list(active["trays"])
        return body


# --- live progress -------------------------------------------------------------
# How far a printing job has got, sent to PUT /v1/printers/{id}/jobs/{task}/progress
# (docs/contracts/print-events.md, "Live progress") so the prints page can show it.

PROGRESS_STATES = {"RUNNING", "PAUSE"}  # the job is on the plate; not while preparing
PROGRESS_MIN_INTERVAL = 20  # s between two reports of a job, however fast it moves
PROGRESS_KEEPALIVE = 60  # s: a report with nothing changed, so a quiet bridge reads as stale
MAX_PROGRESS_COUNT = 1_000_000  # the server's limit on a layer, a layer count and the minutes left


def progress_body(job: dict) -> dict | None:
    """The progress report from the merged job fields: mc_percent, layer_num,
    total_layer_num and mc_remaining_time (minutes; the name is ha-bambulab's,
    not yet seen in a capture here). None without a usable percent."""
    percent = _int(job.get("mc_percent"))
    if percent is None or not 0 <= percent <= 100:
        return None
    body = {"percent": percent}
    for field, name in (
        ("layer_num", "layer"),
        ("total_layer_num", "total_layers"),
        ("mc_remaining_time", "remaining_min"),
    ):
        value = _int(job.get(field))
        if value is not None and 0 <= value <= MAX_PROGRESS_COUNT and (value > 0 or name != "total_layers"):
            body[name] = value
    return body


class ProgressReporter:
    """Decides when to report a job's progress and sends it from a thread of
    its own, so a slow or unreachable server never holds up the MQTT loop.

    A report goes out when the whole percent or the layer changed, at most
    every PROGRESS_MIN_INTERVAL s, and every PROGRESS_KEEPALIVE s while the
    job is on the plate. Only the latest report waits to be sent; one that
    fails is dropped, never retried: the next one says more. A 404 (the
    server has not bound the job yet) and a 409 (it says the job ended) are
    expected and logged only at debug level; after a 409 the job is not
    reported again."""

    def __init__(self, send, spawn=None, clock=time.monotonic):
        self.send = send  # (task_id, body) -> None; raises like put_job_progress
        self.spawn = spawn or (lambda run: threading.Thread(target=run, name="layerdeck-progress", daemon=True).start())
        self.clock = clock
        self.key: str | None = None
        self.sent_at: float | None = None
        self.mark: tuple | None = None  # (percent, layer) last sent
        self.ended: set[str] = set()  # jobs the server says are no longer printing
        self.hold_until = 0.0  # after a 429
        self.slot: tuple[str, dict] | None = None
        self.lock = threading.Lock()
        self.wake = threading.Event()
        self.running = False

    def observe(self, key: str | None, gcode_state: str, job: dict, ready: bool = True) -> dict | None:
        """The report to send now for this job, or None. `ready` is false
        while the job's start event is still waiting to be delivered."""
        if not key or gcode_state not in PROGRESS_STATES or not ready or key in self.ended:
            return None
        now = self.clock()
        if key != self.key:
            self.key, self.sent_at, self.mark = key, None, None
        if now < self.hold_until:
            return None
        body = progress_body(job)
        if body is None:
            return None
        mark = (body["percent"], body.get("layer"))
        if self.sent_at is not None:
            age = now - self.sent_at
            if age < PROGRESS_MIN_INTERVAL or (mark == self.mark and age < PROGRESS_KEEPALIVE):
                return None
        self.sent_at, self.mark = now, mark
        return body

    def offer(self, key: str, body: dict) -> None:
        """Hand a report to the sender; it replaces one not yet sent."""
        with self.lock:
            self.slot = (key, body)
            if not self.running:
                self.running = True
                self.spawn(self._run)
        self.wake.set()

    def _run(self) -> None:
        while True:
            self.wake.wait()
            self.wake.clear()
            self.flush()

    def flush(self) -> None:
        """Send the report waiting in the slot, if any."""
        with self.lock:
            item, self.slot = self.slot, None
        if item is None:
            return
        key, body = item
        try:
            self.send(key, body)
        except Backoff as exc:
            self.hold_until = self.clock() + exc.seconds
            log.debug("progress of job %s: server asked to wait %.0f s", key, exc.seconds)
        except ld.HTTPError as exc:
            if exc.status == 409:
                self.ended.add(key)
                while len(self.ended) > MAX_REMEMBERED_JOBS:
                    self.ended.pop()
            log.debug("progress of job %s not stored (%s)", key, exc.status)
        except (OSError, urllib.error.URLError, PermissionError, ld.InsecureServer) as exc:
            log.debug("progress of job %s not sent (%s); dropped", key, exc)


def put_job_progress(printer_id: str, task_id: str, body: dict) -> None:
    """PUT /v1/printers/{id}/jobs/{task}/progress (docs/contracts/print-events.md)."""
    cfg = ld.load_config()
    token = cfg.get("token")
    if not token:
        raise PermissionError(ld.not_linked_message())
    path = f"/v1/printers/{printer_id}/jobs/{urllib.parse.quote(task_id, safe='')}/progress"
    try:
        ld.request("PUT", cfg.get("server", ld.DEFAULT_SERVER), path, body, token)
    except ld.HTTPError as exc:
        if exc.status == 429:
            raise Backoff(float(_int(exc.headers.get("Retry-After"), 60) or 60)) from exc
        raise


# --- filament loads outside a print --------------------------------------------
# docs/contracts/print-events.md, "Filament loads". Loading or swapping a spool
# from the printer's screen purges filament that no slice accounts for. The
# bridge reports each completed load into the extruder while no job runs; the
# server charges the loaded spool an estimate (a weighing corrects it).
#
# What the printer reports, as Bambu Studio (DeviceManager.cpp,
# DevExtruderSystem.cpp, DevDefs.h) and ha-bambulab (pybambu) read it. None of
# it has been seen in a capture of a real load yet:
# - print.ams.tray_now: the tray feeding the nozzle, a flat index (unit * 4 +
#   tray, an AMS HT as 128 + n), 254 the external spool, 255 none.
# - print.device.extruder.info[].snow (newer and dual-nozzle firmware): the
#   same per extruder, as unit << 8 | tray; tray 0xFF is none.
# - print.ams_status: high byte 0x01 while a filament change runs
#   (AMS_STATUS_MAIN_FILAMENT_CHANGE), 0x00 idle, 0x03 filament loaded.
# - print.stg_cur: 4 changing filament, 22 filament unloading, 24 filament
#   loading (Bambu Studio's get_stage_string). Whether the printer reports it
#   for a load from the screen, outside a job, is not known.

LOAD_STAGES = {4, 22, 24}
AMS_MAIN_FILAMENT_CHANGE = 0x01
LOAD_SETTLE = 20  # s a completed load waits; a job starting meanwhile claims it (its own load)
LOAD_BUCKET = 600  # s: two reports of one slot's load inside one bucket are one load
NO_EXTRUDER_TRAY = 0xFF  # snow's tray byte when the extruder holds nothing


def snow_slot(value) -> int | None:
    """An extruder's snow (unit << 8 | tray) as the flat slot; None when empty.
    Units 254 and 255 are the external holders, which keep their ids."""
    v = _int(value)
    if v is None or v < 0 or v & 0xFF == NO_EXTRUDER_TRAY or v == UNUSED_FILAMENT:
        return None
    return mapping_slot(v)


def feeding_slots(pr: dict) -> dict[int, int | None]:
    """The tray each extruder is fed from, by extruder id, for the extruders
    this message names: device.extruder.info when present, else tray_now
    (extruder 0). Empty when the message says nothing about it."""
    device = pr.get("device") if isinstance(pr.get("device"), dict) else {}
    extruder = device.get("extruder") if isinstance(device.get("extruder"), dict) else {}
    info = extruder.get("info")
    out: dict[int, int | None] = {}
    if isinstance(info, list):
        for entry in info:
            if isinstance(entry, dict) and "snow" in entry and _int(entry.get("id")) is not None:
                out[_int(entry["id"])] = snow_slot(entry["snow"])
        if out:
            return out
    ams = pr.get("ams")
    if isinstance(ams, dict) and "tray_now" in ams:
        out[0] = tray_now_slot(ams["tray_now"])
    return out


class LoadDetector:
    """Finds filament loads done while no job runs: loading a spool, or
    swapping one from the printer's screen.

    A load is the tray feeding an extruder changing to a tray (from another
    one or from none) and the change finishing: the AMS no longer reports a
    filament change and the stage is no longer a filament stage. It counts
    only when no job was active at any point of it, and only after LOAD_SETTLE
    seconds in which no job starts: a job loads its first filament itself, and
    that purge is the job's. An unload (the tray going to none) is never
    reported: the filament goes back to the AMS, and only the cut tip, a few
    millimetres, is lost.

    The first report after a connect is a baseline, not a change: a bridge
    that restarts (or reconnects) while a tray is loaded reports nothing for
    it. A change already running at the baseline is followed to its end and
    reported then; the bridge that went away had not reported it, since it
    reports only finished loads. The server is idempotent on the event's key
    (slot and time bucket), which covers two bridges on one printer."""

    def __init__(self):
        self.reset()

    def reset(self) -> None:
        """Forget the printer: after a connect the next report is a baseline."""
        self.feeding: dict[int, int | None] = {}
        self.ams_status: int | None = None
        self.stage: int | None = None
        self.changes: dict[int, dict] = {}  # extruder -> the change in progress
        self.waiting: list[dict] = []  # finished loads inside their settle time
        self.ready: list[dict] = []  # loads to report

    def busy(self) -> bool:
        main = (self.ams_status >> 8) & 0xFF if self.ams_status is not None else None
        return main == AMS_MAIN_FILAMENT_CHANGE or self.stage in LOAD_STAGES

    def observe(self, msg: dict, state: AmsState, now: float | None = None) -> list[dict]:
        """Read one report (already merged into state); returns the loads that
        became reportable (also kept on ready)."""
        now = time.time() if now is None else now
        pr = msg.get("print") if isinstance(msg, dict) else None
        if isinstance(pr, dict):
            if "ams_status" in pr and _int(pr["ams_status"]) is not None:
                self.ams_status = _int(pr["ams_status"])
            if "stg_cur" in pr and _int(pr["stg_cur"]) is not None:
                self.stage = _int(pr["stg_cur"])
            self._follow(feeding_slots(pr), state, now)
        return self.tick(now, state)

    def _follow(self, feeds: dict[int, int | None], state: AmsState, now: float) -> None:
        in_job = str(state.gcode_state or "").upper() not in IDLE_STATES
        if in_job:
            # A job claims every change in progress: its slice accounts for it.
            for change in self.changes.values():
                change["in_job"] = True
        for ext, slot in feeds.items():
            if ext not in self.feeding:
                # The baseline. A change already running is followed to its end.
                self.feeding[ext] = slot
                if self.busy():
                    self.changes[ext] = {"from": None, "to": slot, "at": now, "in_job": in_job}
                continue
            before, self.feeding[ext] = self.feeding[ext], slot
            if slot != before:
                change = self.changes.setdefault(ext, {"from": before, "to": None, "at": now, "in_job": in_job})
                change["to"], change["at"] = slot, now
                change["in_job"] = change["in_job"] or in_job
        if self.busy():
            return
        for ext, change in sorted(self.changes.items()):
            if change["to"] is None or change["to"] == change["from"]:
                continue  # an unload: the filament went back, only the cut tip is lost
            if change["in_job"]:
                log.debug("filament change to slot %s during a job; the slice accounts for it", change["to"])
                continue
            self.waiting.append({**change, "done": now, "extruder": ext, "tray": dict(state.tray(change["to"]))})
        self.changes.clear()

    def tick(self, now: float, state: AmsState | None = None) -> list[dict]:
        """Move loads past their settle time to ready; returns the new ones.
        A job that starts first claims them: it loaded its own filament."""
        if state is not None and str(state.gcode_state or "").upper() not in IDLE_STATES:
            for load in self.waiting:
                log.debug("load into slot %s followed by a job; left to the job", load["to"])
            self.waiting.clear()
        done = [w for w in self.waiting if now - w["done"] >= LOAD_SETTLE]
        self.waiting = [w for w in self.waiting if now - w["done"] < LOAD_SETTLE]
        events = [self._event(w) for w in done]
        self.ready.extend(events)
        return events

    @staticmethod
    def _event(load: dict) -> dict:
        slot = load["to"]
        tray = load["tray"]
        body = {
            "load_key": f"{slot}@{int(load['at'] // LOAD_BUCKET)}",
            "slot": slot,
            "extruder": load["extruder"],
            "occurred_at": _utc(load["at"]),
            "tray": {
                "material": str(tray.get("tray_type") or "").strip()[:40],
                "name": str(tray.get("tray_sub_brands") or "").strip()[:100],
                "colour_hex": str(tray.get("tray_color") or "").strip()[:9],
                "filament_id": str(tray.get("tray_info_idx") or "").strip()[:20],
                "tray_uuid": str(tray.get("tray_uuid") or "").strip()[:32],
                "tag_uid": str(tray.get("tag_uid") or "").strip()[:20],
            },
        }
        if load["from"] is not None:
            body["previous_slot"] = load["from"]
        if slot not in EXTERNAL_SLOTS:
            body["ams_unit"] = unit_and_tray(slot)[0]
        return body


def replay_loads(capture: dict) -> list[dict]:
    """The loads a capture (--capture) holds, replayed through the detector
    with the capture's own timings: how a real recording becomes a test."""
    state, detector = AmsState(), LoadDetector()
    start = 1_700_000_000.0
    for msg in (capture.get("get_version"), capture.get("pushall")):
        if isinstance(msg, dict):
            state.apply(msg)
            detector.observe(msg, state, now=start)
    last = start
    for delta in capture.get("deltas") or []:
        if isinstance(delta, dict) and isinstance(delta.get("message"), dict):
            last = start + float(delta.get("t") or 0)
            state.apply(delta["message"])
            detector.observe(delta["message"], state, now=last)
    detector.tick(last + LOAD_SETTLE)
    return detector.ready


def post_filament_load(printer_id: str, body: dict) -> dict:
    """POST /v1/printers/{id}/filament-loads (docs/contracts/print-events.md)."""
    cfg = ld.load_config()
    token = cfg.get("token")
    if not token:
        raise PermissionError(ld.not_linked_message())
    try:
        path = f"/v1/printers/{printer_id}/filament-loads"
        _, resp = ld.post(cfg.get("server", ld.DEFAULT_SERVER), path, body, token)
    except ld.HTTPError as exc:
        if exc.status == 429:
            raise Backoff(float(_int(exc.headers.get("Retry-After"), 60) or 60)) from exc
        raise
    return resp


def save_filament_load(printer_id: str, body: dict):
    """Keep a filament load in the outbox (ld.outbox_put); None when the
    outbox cannot be written. The key makes a repeat replace, not add."""
    cfg = ld.load_config()
    return ld.outbox_put(
        "load",
        f"{printer_id}/{body.get('load_key')}",
        "POST",
        f"/v1/printers/{printer_id}/filament-loads",
        body,
        str(cfg.get("server", ld.DEFAULT_SERVER)),
        label=f"filament load into slot {body.get('slot')}",
        group=f"{printer_id}/loads",
    )


# --- a minimal MQTT 3.1.1 client ---------------------------------------------
# Only what the bridge needs: CONNECT, SUBSCRIBE, PUBLISH at QoS 0, PINGREQ
# and DISCONNECT. The printer runs the broker.


def _varint(n: int) -> bytes:
    out = bytearray()
    while True:
        byte, n = n % 128, n // 128
        out.append(byte | (0x80 if n else 0))
        if not n:
            return bytes(out)


def _str(s: str) -> bytes:
    raw = s.encode()
    return struct.pack("!H", len(raw)) + raw


def packet(kind: int, flags: int, body: bytes) -> bytes:
    return bytes([(kind << 4) | flags]) + _varint(len(body)) + body


def connect_packet(client_id: str, username: str, password: str) -> bytes:
    # Protocol "MQTT" level 4, flags: username, password, clean session.
    header = _str("MQTT") + bytes([4, 0xC2]) + struct.pack("!H", KEEPALIVE)
    return packet(1, 0, header + _str(client_id) + _str(username) + _str(password))


def subscribe_packet(topic: str, packet_id: int = 1) -> bytes:
    return packet(8, 2, struct.pack("!H", packet_id) + _str(topic) + b"\x00")


def publish_packet(topic: str, payload: bytes) -> bytes:
    return packet(3, 0, _str(topic) + payload)


def read_packet(sock, deadline: float | None = None, max_size: int = MAX_PACKET) -> tuple[int, int, bytes]:
    """Read one packet: (type, flags, body). The length is checked before any
    body is read, and the whole packet must arrive before deadline (a
    monotonic time), so a peer cannot hold memory or the loop by trickling."""
    first = _read_exact(sock, 1, deadline)[0]
    length, shift = 0, 0
    while True:
        byte = _read_exact(sock, 1, deadline)[0]
        length |= (byte & 0x7F) << shift
        if not byte & 0x80:
            break
        shift += 7
        if shift > 21:
            raise ProtocolError("malformed MQTT remaining length")
    if length > max_size:
        raise ProtocolError(f"MQTT packet of {length} bytes is larger than {max_size}")
    return first >> 4, first & 0x0F, _read_exact(sock, length, deadline)


def _read_exact(sock, n: int, deadline: float | None = None) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        if deadline is not None:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise socket.timeout("read deadline passed")
            sock.settimeout(remaining)
        chunk = sock.recv(min(n - len(buf), 65536))
        if not chunk:
            raise ConnectionError("printer closed the connection")
        buf.extend(chunk)
    return bytes(buf)


def parse_publish(flags: int, body: bytes) -> tuple[str, bytes]:
    if len(body) < 2:
        raise ProtocolError("PUBLISH too short for its topic length")
    (topic_len,) = struct.unpack("!H", body[:2])
    offset = 2 + topic_len + (2 if (flags >> 1) & 0x3 else 0)  # QoS 1 or 2 carries a packet id
    if len(body) < offset:
        raise ProtocolError("PUBLISH shorter than its topic")
    return body[2 : 2 + topic_len].decode("utf-8", errors="replace"), body[offset:]


class Printer:
    """One authenticated MQTT session with a printer."""

    def __init__(self, ip: str, serial: str):
        self.ip, self.serial = ip, serial
        self.sock = None
        self.fingerprint = ""
        self.sequence = 10
        self.last_sent = 0.0

    def open_tls(self, ca_file: str | None = None):
        """Handshake only; nothing is sent to the printer yet."""
        if ca_file:
            ctx = ssl.create_default_context(cafile=ca_file)
            ctx.check_hostname = False  # the certificate names the serial, checked below
        else:
            ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
            ctx.check_hostname = False
            ctx.verify_mode = ssl.CERT_NONE  # verified by the pinned fingerprint instead
        raw = socket.create_connection((self.ip, MQTT_PORT), timeout=CONNECT_TIMEOUT)
        try:
            self.sock = ctx.wrap_socket(raw, server_hostname=self.serial)
        except BaseException:
            raw.close()
            raise
        der = self.sock.getpeercert(binary_form=True)
        if not der:
            self.close()
            raise CertificateNotTrusted("the printer presented no certificate")
        self.fingerprint = hashlib.sha256(der).hexdigest()
        if ca_file:
            subject = dict(item for rdn in self.sock.getpeercert().get("subject", ()) for item in rdn)
            if subject.get("commonName") != self.serial:
                self.close()
                raise CertificateNotTrusted(
                    f"the certificate at {self.ip} is for {subject.get('commonName')!r}, not serial {self.serial}"
                )

    def login(self, access_code: str) -> None:
        deadline = time.monotonic() + CONNECT_TIMEOUT
        self._send(connect_packet(f"layerdeck-ams-{uuid.uuid4().hex[:8]}", MQTT_USER, access_code))
        kind, _, body = read_packet(self.sock, deadline)
        if kind != 2 or len(body) < 2:
            raise ConnectionError("printer did not acknowledge the MQTT connection")
        if body[1] != 0:
            # 4 and 5 are bad username/password: the access code is wrong.
            raise PermissionError(f"printer refused the connection (code {body[1]}); check the LAN access code")
        self._send(subscribe_packet(f"device/{self.serial}/report"))
        while True:  # wait for SUBACK, so the replies to what follows are not missed
            kind, flags, body = read_packet(self.sock, deadline)
            if kind == 9:
                break

    def request(self, payload: dict) -> None:
        self.sequence += 1
        for section in payload.values():
            if isinstance(section, dict):
                section["sequence_id"] = str(self.sequence)
        self._send(publish_packet(f"device/{self.serial}/request", json.dumps(payload).encode()))

    def ask_full_state(self) -> None:
        self.request({"info": {"command": "get_version"}})
        self.request({"pushing": {"command": "pushall"}})

    def ping_if_due(self) -> None:
        if time.monotonic() - self.last_sent >= KEEPALIVE / 2:
            self._send(packet(12, 0, b""))

    def read_message(self, timeout: float) -> dict | None:
        """The next report as JSON, or None when none arrived within timeout.
        A malformed or non-report packet is skipped."""
        if not self.sock.pending():  # TLS may already hold a decrypted record select cannot see
            ready, _, _ = select.select([self.sock], [], [], max(0.0, timeout))
            if not ready:
                return None
        kind, flags, body = read_packet(self.sock, time.monotonic() + CONNECT_TIMEOUT)
        if kind != 3:
            return None
        _, payload = parse_publish(flags, body)
        try:
            msg = json.loads(payload)
        except ValueError:
            return None
        return msg if isinstance(msg, dict) else None

    def _send(self, data: bytes) -> None:
        self.sock.sendall(data)
        self.last_sent = time.monotonic()

    def close(self) -> None:
        if self.sock is None:
            return
        try:
            self.sock.sendall(packet(14, 0, b""))  # DISCONNECT
        except OSError:
            pass
        try:
            self.sock.close()
        except OSError:
            pass
        self.sock = None


# --- config ------------------------------------------------------------------


def printers_from_config(cfg: dict) -> dict:
    return cfg.setdefault("ams_printers", {})


_config_lock = threading.Lock()  # `--all` runs one thread per printer


def update_printer_entry(serial: str, **values) -> dict:
    """Reload the config, change one printer's entry, save. Reloading first
    keeps a token or another printer's pin saved meanwhile by another process."""
    with _config_lock:
        cfg = ld.load_config()
        entry = printers_from_config(cfg).setdefault(serial, {})
        for key, value in values.items():
            if value is None:
                entry.pop(key, None)
            else:
                entry[key] = value
        ld.save_config(cfg)
        return entry


def access_code_for(entry: dict, serial: str, env_allowed: bool, interactive: bool) -> str:
    code = (os.environ.get("LAYERDECK_ACCESS_CODE") if env_allowed else None) or entry.get("access_code")
    if code:
        return code
    if not interactive:
        raise PermissionError(f"no access code for printer {serial}; run once in a terminal")
    try:
        code = getpass.getpass(f"LAN access code for printer {serial}: ").strip()
    except EOFError:  # Ctrl-D, or the terminal went away
        code = ""
    if not code:  # an empty code would be saved and then refused by the printer
        raise PermissionError(f"the access code for printer {serial} was not entered; nothing was saved")
    update_printer_entry(serial, access_code=code)
    return code


def trust_certificate(printer: Printer, entry: dict, args) -> None:
    """Decide whether the certificate just presented may receive the access
    code. A pinned fingerprint must match. A new one is trusted only when a
    person says so: interactively, or with --trust-new-cert naming it."""
    if args.ca_file:
        return
    pinned = entry.get("cert_sha256")
    if pinned and printer.fingerprint == pinned and not args.repin:
        return
    if pinned and printer.fingerprint != pinned and not args.repin:
        raise CertificateMismatch(
            f"printer at {printer.ip} presented a different TLS certificate than before "
            f"(sha256 {printer.fingerprint}); not sending the access code. If you replaced or reset "
            "the printer, run once with --repin."
        )
    if args.trust_new_cert and args.trust_new_cert.lower() == printer.fingerprint:
        accepted = True
    elif sys.stdin.isatty():
        print(f"Printer {printer.serial} at {printer.ip} presents a certificate with sha256", file=sys.stderr)
        print(f"  {printer.fingerprint}", file=sys.stderr)
        print("Only accept it on a network you trust; nothing has been sent yet.", file=sys.stderr)
        try:
            accepted = input("Trust this printer? [y/N] ").strip().lower() in {"y", "yes"}
        except EOFError:
            accepted = False
    else:
        accepted = False
    if not accepted:
        raise CertificateNotTrusted(
            f"not trusting the certificate of {printer.serial} (sha256 {printer.fingerprint}); "
            "run in a terminal to approve it, or pass --trust-new-cert with that fingerprint"
        )
    update_printer_entry(printer.serial, cert_sha256=printer.fingerprint)
    entry["cert_sha256"] = printer.fingerprint
    args.repin = False  # once: a long --watch must not keep accepting new certificates
    log.warning("pinned the TLS certificate of printer %s (sha256 %s)", printer.serial, printer.fingerprint)


# --- server ------------------------------------------------------------------


class Backoff(Exception):
    def __init__(self, seconds: float):
        super().__init__(f"server asked to wait {seconds:.0f} s")
        self.seconds = seconds


def post_report(printer_id: str, body: dict) -> dict:
    cfg = ld.load_config()  # fresh: the token may have been relinked meanwhile
    token = cfg.get("token")
    if not token:
        raise PermissionError(ld.not_linked_message())
    try:
        _, resp = ld.post(cfg.get("server", ld.DEFAULT_SERVER), f"/v1/printers/{printer_id}/ams", body, token)
    except ld.HTTPError as exc:
        if exc.status == 429:
            raise Backoff(float(_int(exc.headers.get("Retry-After"), 60) or 60)) from exc
        raise
    return resp


def post_print_event(printer_id: str, body: dict) -> dict:
    """POST /v1/printers/{id}/print-events (docs/contracts/print-events.md)."""
    cfg = ld.load_config()
    token = cfg.get("token")
    if not token:
        raise PermissionError(ld.not_linked_message())
    try:
        _, resp = ld.post(cfg.get("server", ld.DEFAULT_SERVER), f"/v1/printers/{printer_id}/print-events", body, token)
    except ld.HTTPError as exc:
        if exc.status == 429:
            raise Backoff(float(_int(exc.headers.get("Retry-After"), 60) or 60)) from exc
        raise
    return resp


def save_print_event(printer_id: str, body: dict):
    """Keep a print event in the outbox (ld.outbox_put) to send in order;
    None when the outbox cannot be written. The tray report is never kept:
    each one is the whole AMS and the next supersedes it."""
    cfg = ld.load_config()
    task = str(body.get("task_id") or "")
    return ld.outbox_put(
        "event",
        f"{printer_id}/{task}/{body.get('state')}",
        "POST",
        f"/v1/printers/{printer_id}/print-events",
        body,
        str(cfg.get("server", ld.DEFAULT_SERVER)),
        label=f"{body.get('subtask_name') or task} {body.get('state')}",
        group=f"{printer_id}/{task}",
    )


def save_job_preview(printer_id: str, task_id: str, body: dict):
    """Keep a job's plate image in the outbox, after the job's events; None
    when it is too big to keep or the outbox cannot be written."""
    cfg = ld.load_config()
    return ld.outbox_put(
        "preview",
        f"{printer_id}/{task_id}",
        "PUT",
        f"/v1/printers/{printer_id}/jobs/{urllib.parse.quote(task_id, safe='')}/preview",
        body,
        str(cfg.get("server", ld.DEFAULT_SERVER)),
        label=f"plate image of job {task_id}",
        group=f"{printer_id}/{task_id}",
    )


def assign_spool(printer_id: str, slot: int, spool_id: str) -> None:
    cfg = ld.load_config()
    ld.request(
        "PUT",
        cfg.get("server", ld.DEFAULT_SERVER),
        f"/v1/printers/{printer_id}/slots/{slot}",
        {"spool_id": spool_id},
        cfg.get("token"),
    )


def ask_for_spools(printer_id: str, slots: list[dict]) -> bool:
    """--ask: offer the ranked candidates of every tray that needs a spool.
    Returns True when anything was assigned."""
    assigned = False
    for slot in slots:
        cands = slot.get("candidates") or []
        if slot.get("status") != "needs_confirmation" or not cands:
            continue
        print(f"\nSlot {slot['slot_index'] + 1} holds a spool Layerdeck does not know yet. Which is it?")
        for n, cand in enumerate(cands, 1):
            dist = cand.get("colour_distance")
            near = "" if dist is None else f", colour distance {dist:.2f}"
            print(f"  {n}. {cand['short_code']}  {cand['label']}  ({cand['current_weight_g']:.0f} g{near})")
        choice = input("  number, or Enter to skip: ").strip()
        if not choice.isdigit() or not 1 <= int(choice) <= len(cands):
            continue
        assign_spool(printer_id, slot["slot_index"], cands[int(choice) - 1]["spool_id"])
        assigned = True
    return assigned


# --- writing to the printer ----------------------------------------------------


def tray_setting(slot: int, push: dict, tray: dict) -> dict | None:
    """The ams_filament_setting command that makes the tray match push, or
    None when it already does or nothing safe can be sent. Unknown values keep
    what the tray has: a colour is never invented, temperatures are sent only
    as a pair."""
    unit_id, tray_id = unit_and_tray(slot)
    colour = str(tray.get("tray_color") or "")
    if push.get("colour_hex"):
        colour = push["colour_hex"].lstrip("#").upper() + "FF"
    tmin, tmax = push.get("nozzle_temp_min"), push.get("nozzle_temp_max")
    if tmin is None or tmax is None:
        tmin, tmax = _int(tray.get("nozzle_temp_min"), 0), _int(tray.get("nozzle_temp_max"), 0)
    want = {
        "tray_type": push.get("material") or tray.get("tray_type") or "",
        "tray_info_idx": push.get("filament_id") or tray.get("tray_info_idx") or "",
        "tray_color": colour,
        "nozzle_temp_min": tmin,
        "nozzle_temp_max": tmax,
    }
    have = {
        "tray_type": tray.get("tray_type") or "",
        "tray_info_idx": tray.get("tray_info_idx") or "",
        "tray_color": str(tray.get("tray_color") or "").upper(),
        "nozzle_temp_min": _int(tray.get("nozzle_temp_min"), 0),
        "nozzle_temp_max": _int(tray.get("nozzle_temp_max"), 0),
    }
    if not want["tray_type"] or not want["tray_color"] or want == have:
        return None
    return {
        "print": {
            "command": "ams_filament_setting",
            "ams_id": unit_id,
            "tray_id": tray_id,
            "slot_id": tray_id,
            "setting_id": "",
            **want,
        }
    }


def k_setting(slot: int, k: float, tray: dict) -> dict | None:
    """Experimental: the legacy extrusion_cali_set form Bambu Studio sends,
    with the global tray index. None when the tray already has k."""
    if not 0 < k <= MAX_K:
        return None
    current = tray.get("k")
    try:
        if current is not None and abs(float(current) - k) < 0.0005:
            return None
    except (TypeError, ValueError):
        pass
    unit_id, tray_id = unit_and_tray(slot)
    global_tray = unit_id * SLOTS_PER_UNIT + tray_id if unit_id < HT_UNIT_BASE else unit_id
    return {"print": {"command": "extrusion_cali_set", "tray_id": global_tray, "k_value": round(k, 4), "n_coef": 1.4}}


def pushes_for(state: AmsState, slots: list[dict], push_k: bool) -> list[tuple[int, dict]]:
    """What to write after a sync. Only to a tray without RFID (a Bambu spool's
    tag is the printer's own truth), only for a spool a person chose, and only
    while the printer is not printing."""
    if state.gcode_state and state.gcode_state.upper() not in IDLE_STATES:
        return []
    out = []
    for slot in slots:
        push = slot.get("push")
        if not push or slot.get("assigned_by") not in PUSH_ASSIGNERS:
            continue
        if slot["slot_index"] in EXTERNAL_SLOTS:
            continue  # writing an external holder is not supported yet
        tray = state.tray(slot["slot_index"])
        if _nonzero(tray.get("tray_uuid")):
            continue
        cmd = tray_setting(slot["slot_index"], push, tray)
        if cmd:
            out.append((slot["slot_index"], cmd))
        if push_k and push.get("k_value") is not None:
            kcmd = k_setting(slot["slot_index"], float(push["k_value"]), tray)
            if kcmd:
                out.append((slot["slot_index"], kcmd))
    return out


def report_refusals(msg: dict) -> None:
    pr = msg.get("print") if isinstance(msg, dict) else None
    if not isinstance(pr, dict) or pr.get("command") not in {"ams_filament_setting", "extrusion_cali_set"}:
        return
    if str(pr.get("result", "")).lower() not in {"", "success"}:
        print(
            f"the printer refused {pr['command']} ({pr.get('reason') or pr.get('result')}); writing from a third-party "
            "tool may need LAN-only mode with Developer Mode on",
            file=sys.stderr,
        )


# --- plate preview over FTPS ---------------------------------------------------
# Bambu Studio puts no thumbnail in the G-code it sends to a Bambu printer: the
# plate images live in the .gcode.3mf it uploads (Metadata/plate_<N>.png, also
# plate_<N>_small.png and top_<N>.png). The bridge reads that file from the
# printer's own storage over FTPS: implicit TLS on port 990, user bblp, the LAN
# access code as the password, as ha-bambulab and Bambu Studio do. A 3MF is a
# ZIP, so when the server takes REST the bridge reads its central directory
# from the end and then the one member, never the whole file.

FTPS_PORT = 990
PREVIEW_CONNECT_TIMEOUT = 10  # seconds for the TLS handshake and each reply
PREVIEW_TOTAL_TIMEOUT = 60  # seconds for one whole attempt
PREVIEW_DOWNLOAD_CAP = 50 * 1024 * 1024  # without REST, a larger 3MF is not downloaded
PREVIEW_BLOCK = 64 * 1024  # each ranged read fetches at least this much
PREVIEW_RANGE_BUDGET = 4 * 1024 * 1024  # ranged reads past this many bytes give up
PREVIEW_MAX_CANDIDATES = 8
PREVIEW_UPLOAD_TRIES = 5
PREVIEW_REMEMBERED_JOBS = 50
PNG_MAGIC = b"\x89PNG\r\n\x1a\n"
_PLATE_GCODE_RE = re.compile(r"(?:^|/)plate_(\d{1,3})\.gcode$", re.IGNORECASE)
_STORAGE_PREFIXES = ("/sdcard", "/mnt/sdcard", "/media/sdcard")


class PreviewError(Exception):
    """The plate preview could not be read. tried lists the paths looked at."""

    def __init__(self, message: str, tried: list[str] | None = None):
        super().__init__(message)
        self.tried = list(tried or [])


class ImplicitFTPS(ftplib.FTP_TLS):
    """FTP over implicit TLS: the control connection is TLS from its first
    byte (port 990), so there is no AUTH TLS. The data connection reuses the
    control connection's TLS session, which Bambu firmware asks for.

    A transfer is never closed with a TLS shutdown (ftplib's retrbinary does
    one, and some servers never answer it): FtpsSource reads the data
    connection itself and closes it."""

    def __init__(self, context: ssl.SSLContext, server_name: str, timeout: float):
        super().__init__(context=context, timeout=timeout)
        self.server_name = server_name

    def connect(self, host="", port=0, timeout=-999, source_address=None):
        self.host, self.port = host, port or FTPS_PORT
        if timeout != -999:
            self.timeout = timeout
        raw = socket.create_connection((self.host, self.port), self.timeout)
        try:
            self.sock = self.context.wrap_socket(raw, server_hostname=self.server_name)
        except BaseException:
            raw.close()
            raise
        self.af = self.sock.family
        self.file = self.sock.makefile("r", encoding=self.encoding)
        self.welcome = self.getresp()
        return self.welcome

    def ntransfercmd(self, cmd, rest=None):
        conn, size = ftplib.FTP.ntransfercmd(self, cmd, rest)
        if self._prot_p:
            try:
                conn = self.context.wrap_socket(conn, server_hostname=self.server_name, session=self.sock.session)
            except BaseException:
                conn.close()
                raise
        return conn, size


def ftps_context(ca_file: str | None) -> ssl.SSLContext:
    """The same trust as the MQTT connection: Bambu's CA when given, else no
    chain check and the pinned fingerprint instead (check_ftps_certificate)."""
    if ca_file:
        ctx = ssl.create_default_context(cafile=ca_file)
        ctx.check_hostname = False  # the certificate names the serial, checked after the handshake
        return ctx
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE  # verified by the pinned fingerprint instead
    return ctx


def check_ftps_certificate(sock, serial: str, entry: dict, ca_file: str | None, confirm=None) -> str:
    """Decide, before the access code is sent, whether the FTPS server is the
    printer. With a CA file the certificate must name the serial. Otherwise
    its fingerprint must be the MQTT one pinned for the printer, or one pinned
    for FTPS by a person (confirm, from --preview-test in a terminal).
    Returns the fingerprint."""
    der = sock.getpeercert(binary_form=True)
    if not der:
        raise CertificateNotTrusted("the printer's FTPS server presented no certificate")
    fingerprint = hashlib.sha256(der).hexdigest()
    if ca_file:
        subject = dict(item for rdn in sock.getpeercert().get("subject", ()) for item in rdn)
        if subject.get("commonName") != serial:
            raise CertificateNotTrusted(f"the FTPS certificate is for {subject.get('commonName')!r}, not {serial}")
        return fingerprint
    pinned = {entry.get("cert_sha256"), entry.get("ftps_cert_sha256")} - {None, ""}
    if fingerprint in pinned:
        return fingerprint
    if not pinned:
        raise CertificateNotTrusted(f"no certificate pinned for {serial} yet; run the bridge once in a terminal")
    if confirm is not None and confirm(fingerprint):
        update_printer_entry(serial, ftps_cert_sha256=fingerprint)
        entry["ftps_cert_sha256"] = fingerprint
        return fingerprint
    raise CertificateMismatch(
        f"the printer's FTPS certificate (sha256 {fingerprint}) is not the one pinned for {serial}; "
        "not sending the access code. Run --preview-test in a terminal to review it."
    )


class FtpsSource:
    """Read-only access to files on the printer, the small interface the
    preview code needs (tests replace it): size, ranged reads, whole reads
    under a cap, and a directory listing. A session that breaks mid-way is
    reopened on the next call."""

    def __init__(self, ip: str, serial: str, access_code: str, entry: dict, ca_file: str | None, deadline: float,
                 confirm=None):  # fmt: skip
        self.ip, self.serial, self.entry, self.ca_file = ip, serial, entry, ca_file
        self._code = access_code
        self.deadline, self.confirm = deadline, confirm
        self.ftp: ImplicitFTPS | None = None
        self._rest: bool | None = None

    def _timeout(self) -> float:
        left = self.deadline - time.monotonic()
        if left <= 0:
            raise TimeoutError("reading the plate preview took too long")
        return min(PREVIEW_CONNECT_TIMEOUT, left)

    def _session(self) -> ImplicitFTPS:
        if self.ftp is not None:
            self.ftp.sock.settimeout(self._timeout())
            return self.ftp
        ftp = ImplicitFTPS(ftps_context(self.ca_file), self.serial, self._timeout())
        try:
            ftp.connect(self.ip, FTPS_PORT)
            check_ftps_certificate(ftp.sock, self.serial, self.entry, self.ca_file, self.confirm)
            ftp.login(MQTT_USER, self._code)
            ftp.prot_p()
            ftp.voidcmd("TYPE I")
        except BaseException:
            _close_quietly(ftp)
            raise
        self.ftp = ftp
        return ftp

    def _drop(self) -> None:
        if self.ftp is not None:
            _close_quietly(self.ftp)
        self.ftp = None

    def close(self) -> None:
        if self.ftp is not None:
            try:
                self.ftp.quit()
            except (OSError, EOFError, ftplib.Error):
                pass
        self._drop()

    def size(self, path: str) -> int | None:
        """The file's size; None when it is not there. SIZE refused as a
        command (not as a missing file) is -1: the size is unknown."""
        ftp = self._session()
        try:
            resp = ftp.sendcmd(f"SIZE {path}")
        except ftplib.error_perm as exc:
            return -1 if str(exc)[:3] in ("500", "501", "502", "504") else None
        try:
            return int(resp[3:].strip())
        except ValueError:
            return -1

    def supports_rest(self) -> bool:
        if self._rest is None:
            try:
                self._rest = self._session().sendcmd("REST 0").startswith("350")
            except ftplib.Error:
                self._rest = False
        return self._rest

    def _transfer(self, cmd: str, rest: int | None, limit: int, out) -> int:
        """Run one data transfer, writing at most limit bytes to out; returns
        how many. A transfer read to its end is closed with a TLS shutdown,
        which keeps the TLS session resumable for the next data connection.
        One stopped before its end cannot be: the whole session is closed
        then, and the next call logs in again."""
        ftp = self._session()
        complete = False
        written = 0
        try:
            conn = ftp.transfercmd(cmd, rest)
            try:
                conn.settimeout(self._timeout())
                while written < limit:
                    chunk = conn.recv(min(65536, limit - written))
                    if not chunk:
                        complete = True
                        break
                    out.write(chunk)
                    written += len(chunk)
                    self._timeout()
                if complete and isinstance(conn, ssl.SSLSocket):
                    try:
                        conn.unwrap()
                    except (OSError, ValueError):
                        pass
            finally:
                conn.close()
            if not complete:
                self._drop()
                return written
            ftp.voidresp()
        except (OSError, EOFError):
            self._drop()  # the control connection is in an unknown state now
            raise
        return written

    def read_range(self, path: str, offset: int, length: int) -> bytes:
        buf = io.BytesIO()
        self._transfer(f"RETR {path}", offset or None, length, buf)
        return buf.getvalue()

    def read_all(self, path: str, cap: int, out) -> int:
        n = self._transfer(f"RETR {path}", None, cap + 1, out)
        if n > cap:
            raise PreviewError(f"{path} is over {cap // (1024 * 1024)} MB; not downloading it")
        return n

    def listdir(self, path: str) -> list[str]:
        buf = io.BytesIO()
        try:
            self._transfer(f"NLST {path}", None, 256 * 1024, buf)
        except ftplib.Error:
            return []
        names = buf.getvalue().decode("utf-8", "replace").splitlines()
        return [n.strip().rsplit("/", 1)[-1] for n in names if n.strip()]


def _close_quietly(ftp) -> None:
    try:
        ftp.close()
    except OSError:
        pass


class RangeFile(io.RawIOBase):
    """A seekable, read-only view of a remote file made of ranged reads, for
    zipfile: it reads the end of central directory, the central directory and
    one member, each fetched once. Reads past PREVIEW_RANGE_BUDGET bytes in
    total raise PreviewError."""

    def __init__(self, source, path: str, size: int, block: int = PREVIEW_BLOCK, budget: int = PREVIEW_RANGE_BUDGET):
        super().__init__()
        self.source, self.path, self.size = source, path, size
        self.block, self.budget = block, budget
        self.pos = 0
        self.fetched = 0
        self.segments: list[tuple[int, bytes]] = []

    def readable(self) -> bool:
        return True

    def seekable(self) -> bool:
        return True

    def tell(self) -> int:
        return self.pos

    def seek(self, offset: int, whence: int = io.SEEK_SET) -> int:
        base = {io.SEEK_SET: 0, io.SEEK_CUR: self.pos, io.SEEK_END: self.size}[whence]
        if base + offset < 0:
            raise ValueError("negative seek position")
        self.pos = base + offset
        return self.pos

    def _cached(self, off: int) -> bytes:
        for start, data in self.segments:
            if start <= off < start + len(data):
                return data[off - start :]
        return b""

    def _fetch(self, off: int, n: int) -> bytes:
        """Fetch from off, at least one block. A read in the last block takes
        the whole last block, so the end of central directory, the ZIP64
        locator and (in a 3MF) the central directory come in one transfer."""
        start = off
        if off + n > self.size - self.block:
            start = min(off, max(0, self.size - self.block))
        length = min(max(n + off - start, self.block), self.size - start)
        if self.fetched + length > self.budget:
            raise PreviewError(f"reading {self.path} needs more than {self.budget} bytes; giving up")
        # A read that ends at the end of the file asks for one byte more, so
        # the transfer runs to its end and the FTPS session stays usable.
        ask = length + 1 if start + length >= self.size else length
        data = self.source.read_range(self.path, start, ask)[:length]
        if len(data) <= off - start:
            raise PreviewError(f"the printer sent nothing for {self.path} at offset {off}")
        self.fetched += len(data)
        self.segments.append((start, data))
        return data[off - start :]

    def read(self, n: int = -1) -> bytes:
        if n is None or n < 0:
            n = self.size - self.pos
        n = max(0, min(n, self.size - self.pos))
        out = bytearray()
        while len(out) < n:
            off = self.pos + len(out)
            chunk = self._cached(off) or self._fetch(off, n - len(out))
            out += chunk[: n - len(out)]
        self.pos += len(out)
        return bytes(out)

    def readinto(self, b) -> int:
        data = self.read(len(b))
        b[: len(data)] = data
        return len(data)


def plate_from_gcode_file(gcode_file: str) -> int | None:
    """The plate a job runs, from the printer's gcode_file
    (`/data/Metadata/plate_2.gcode`, `Metadata/plate_2.gcode`); None when it
    does not say."""
    m = _PLATE_GCODE_RE.search(str(gcode_file or "").strip())
    return int(m.group(1)) if m and int(m.group(1)) > 0 else None


def plate_from_members(names: list[str]) -> int | None:
    """A .gcode.3mf sliced for one plate holds that plate's G-code only."""
    plates = {int(m.group(1)) for n in names if n.startswith("Metadata/") for m in [_PLATE_GCODE_RE.search(n)] if m}
    return plates.pop() if len(plates) == 1 else None


def _safe_name(name: str) -> bool:
    return bool(name) and not any(c in name for c in "\r\n\0") and ".." not in name.split("/")


def _storage_path(path: str) -> str:
    for prefix in _STORAGE_PREFIXES:
        if path.startswith(prefix + "/"):
            return path[len(prefix) :]
    return path


def preview_candidates(gcode_file: str, subtask_name: str) -> list[str]:
    """Where the job's 3MF may be on the printer, most likely first, at most
    PREVIEW_MAX_CANDIDATES: the gcode_file itself when it names a 3MF, then
    the job's name in /cache (where a job sent from Studio lands) and at the
    top of the storage, as .gcode.3mf and .3mf."""
    out: list[str] = []

    def add(path: str) -> None:
        if _safe_name(path) and path not in out:
            out.append(path)

    gfile = str(gcode_file or "").strip()
    if "://" in gfile:  # a cloud job's URL: only its file name means anything here
        gfile = gfile.split("?", 1)[0].rsplit("/", 1)[-1]
    if gfile.lower().endswith(".3mf"):
        if gfile.startswith("/"):
            add(_storage_path(gfile))
        else:
            add("/cache/" + gfile)
            add("/" + gfile)
    raw = str(subtask_name or "").strip()
    for name in dict.fromkeys([html.unescape(raw), raw]):
        if not name or "/" in name:
            continue
        files = [name] if name.lower().endswith(".3mf") else [f"{name}.gcode.3mf", f"{name}.3mf"]
        for f in files:
            add(f"/cache/{f}")
            add(f"/{f}")
    return out[:PREVIEW_MAX_CANDIDATES]


def _base(name: str) -> str:
    name = name.rsplit("/", 1)[-1].lower()
    for ext in (".gcode.3mf", ".3mf"):
        if name.endswith(ext):
            return name[: -len(ext)]
    return name


def find_in_listing(source, subtask_name: str) -> str | None:
    """The 3MF in /cache or / whose name is the job's, when no candidate
    path was there."""
    want = {_base(html.unescape(subtask_name or "")), _base(subtask_name or "")} - {""}
    if not want:
        return None
    for folder in ("/cache", "/"):
        for name in source.listdir(folder):
            if name.lower().endswith(".3mf") and _base(name) in want and _safe_name(name):
                return f"{folder.rstrip('/')}/{name}"
    return None


def preview_members(plate: int) -> list[str]:
    return [f"Metadata/plate_{plate}.png", f"Metadata/plate_{plate}_small.png", f"Metadata/top_{plate}.png"]


def valid_preview(data: bytes) -> bool:
    return 0 < len(data) <= ld.MAX_PREVIEW_BYTES and data.startswith(PNG_MAGIC)


def extract_preview(zf: zipfile.ZipFile, gcode_file: str) -> tuple[str, bytes]:
    """The plate image of the job from an open 3MF: plate_<N>.png, else the
    small one, else the top view, the first that is a PNG of at most
    MAX_PREVIEW_BYTES. A member over the cap is skipped unread."""
    names = zf.namelist()
    plate = plate_from_gcode_file(gcode_file) or plate_from_members(names) or 1
    for member in preview_members(plate):
        try:
            info = zf.getinfo(member)
        except KeyError:
            continue
        if info.file_size == 0 or info.file_size > ld.MAX_PREVIEW_BYTES:
            log.info("skipping %s: %d bytes", member, info.file_size)
            continue
        data = zf.read(member)
        if valid_preview(data):
            return member, data
    raise PreviewError(f"the 3MF has no usable image of plate {plate}")


def png_size(data: bytes) -> tuple[int, int] | None:
    if len(data) >= 24 and data.startswith(PNG_MAGIC) and data[12:16] == b"IHDR":
        return struct.unpack(">II", data[16:24])
    return None


def plate_grams(zf: zipfile.ZipFile, gcode_file: str) -> list[float]:
    """Studio slice_info.config uses one-based plate and filament IDs.
    Read only the active plate. A malformed optional member costs no image."""
    try:
        info = zf.getinfo("Metadata/slice_info.config")
        if info.file_size > 1024 * 1024:
            return []
        raw = zf.read(info)
        if b"<!DOCTYPE" in raw or b"<!ENTITY" in raw or b"\x00" in raw:
            return []
        plates = ET.fromstring(raw).findall("plate")
        index = plate_from_gcode_file(gcode_file) or plate_from_members(zf.namelist())
        for plate in plates:
            ident = plate.find("metadata[@key='index']")
            if ident is None or not index:
                if len(plates) != 1:
                    continue
            elif int(ident.attrib["value"]) != index:
                continue
            grams: list[float] = []
            seen: set[int] = set()
            for filament in plate.findall("filament"):
                slot = int(filament.attrib["id"])
                used = float(filament.attrib["used_g"])
                if not 1 <= slot <= 64 or not 0 <= used <= 100000:
                    return []
                grams.extend([0.0] * (slot - len(grams)))
                if slot in seen:
                    return []
                seen.add(slot)
                grams[slot - 1] = used
            return grams if any(grams) else []
    except (KeyError, ValueError, ET.ParseError, zipfile.BadZipFile, RuntimeError, LookupError):
        return []
    return []


def plate_evidence(zf: zipfile.ZipFile, gcode_file: str) -> dict:
    grams = plate_grams(zf, gcode_file)
    try:
        member, png = extract_preview(zf, gcode_file)
    except PreviewError:
        if not grams:
            raise
        member, png = "", b""
    return {"member": member, "png": png, "filament_g": grams}


def read_preview(source, gcode_file: str, subtask_name: str, paths: list[str] | None = None) -> dict:
    """Find the job's 3MF through source and return {path, member, png,
    ranged, size}. Raises PreviewError (with the paths tried) when there is
    none, or ftplib / OSError errors from the printer."""
    tried: list[str] = []
    found: tuple[str, int] | None = None
    for path in paths or preview_candidates(gcode_file, subtask_name):
        tried.append(path)
        size = source.size(path)
        if size is not None:
            found = (path, size)
            break
    if found is None and not paths:
        path = find_in_listing(source, subtask_name)
        if path:
            tried.append(path)
            size = source.size(path)
            if size is not None:
                found = (path, size)
    if found is None:
        raise PreviewError("the job's 3MF is not on the printer", tried)
    path, size = found
    if size > 0 and source.supports_rest():
        try:
            with zipfile.ZipFile(RangeFile(source, path, size)) as zf:
                evidence = plate_evidence(zf, gcode_file)
            return {"path": path, **evidence, "ranged": True, "size": size}
        except (zipfile.BadZipFile, ftplib.Error, OSError, EOFError) as exc:
            log.info("ranged read of %s failed (%s); downloading it instead", path, exc)
    if size > PREVIEW_DOWNLOAD_CAP:
        raise PreviewError(f"{path} is {size} bytes, over the {PREVIEW_DOWNLOAD_CAP} byte cap", tried)
    with tempfile.SpooledTemporaryFile(max_size=4 * 1024 * 1024) as tmp:
        source.read_all(path, PREVIEW_DOWNLOAD_CAP, tmp)
        tmp.seek(0)
        try:
            with zipfile.ZipFile(tmp) as zf:
                evidence = plate_evidence(zf, gcode_file)
        except zipfile.BadZipFile as exc:
            raise PreviewError(f"{path} is not a 3MF ({exc})", tried) from exc
    return {"path": path, **evidence, "ranged": False, "size": size}


def preview_body(png: bytes) -> dict:
    """The body of PUT /v1/printers/{id}/jobs/{task}/preview, the shape the
    print script sends a preview in."""
    return {"kind": "plate", "content_type": "image/png", "data_b64": base64.b64encode(png).decode("ascii")}


def put_job_preview(printer_id: str, task_id: str, body: dict) -> dict:
    """PUT /v1/printers/{id}/jobs/{task}/preview (docs/contracts/print-events.md)."""
    cfg = ld.load_config()
    token = cfg.get("token")
    if not token:
        raise PermissionError(ld.not_linked_message())
    path = f"/v1/printers/{printer_id}/jobs/{urllib.parse.quote(task_id, safe='')}/preview"
    try:
        _, resp = ld.request("PUT", cfg.get("server", ld.DEFAULT_SERVER), path, body, token)
    except ld.HTTPError as exc:
        if exc.status == 429:
            raise Backoff(float(_int(exc.headers.get("Retry-After"), 60) or 60)) from exc
        raise
    return resp


def preview_enabled(args, cfg: dict | None = None) -> bool:
    """On unless --no-preview, or "ams_preview": false in the config."""
    if getattr(args, "no_preview", False):
        return False
    cfg = ld.load_config() if cfg is None else cfg
    return cfg.get("ams_preview", True) is not False


class PreviewFetcher:
    """Fetches each job's plate preview once, in a worker thread so the MQTT
    loop never waits on it, and queues it for upload. A failed fetch logs one
    warning and is tried once more, when the job ends. Never raises into the
    bridge."""

    def __init__(self, fetch, spawn=None):
        self.fetch = fetch  # (job dict) -> request body; raises on failure
        self.spawn = spawn or (lambda fn: threading.Thread(target=fn, name="layerdeck-preview", daemon=True).start())
        self.lock = threading.Lock()
        self.jobs: dict[str, dict] = {}

    def _job(self, key: str) -> dict:
        job = self.jobs.get(key)
        if job is None:
            job = self.jobs[key] = {"attempts": 0, "running": False, "body": None, "done": False,
                                    "tries": 0, "next": 0.0}  # fmt: skip
            while len(self.jobs) > PREVIEW_REMEMBERED_JOBS:
                self.jobs.pop(next(iter(self.jobs)))
        return job

    def schedule(self, key: str, job: dict) -> bool:
        """Start a fetch for the job unless one is running, one succeeded, or
        both attempts are spent. True when one started."""
        with self.lock:
            state = self._job(key)
            if state["running"] or state["done"] or state["body"] is not None or state["attempts"] >= 2:
                return False
            state["attempts"] += 1
            state["running"] = True
            attempt = state["attempts"]
        self.spawn(lambda: self._run(key, dict(job), attempt))
        return True

    def _run(self, key: str, job: dict, attempt: int) -> None:
        body = None
        try:
            body = self.fetch(job)
        except Exception as exc:  # noqa: BLE001 — a preview never stops the bridge
            message = f"plate preview of job {key} not read: {exc}"
            if attempt == 1:
                log.warning("%s; trying once more when the job ends", message)
            else:
                log.info(message)
        with self.lock:
            state = self._job(key)
            state["running"] = False
            if body is not None:
                state["body"] = body

    def ready(self, now: float) -> list[tuple[str, dict]]:
        with self.lock:
            return [(k, s["body"]) for k, s in self.jobs.items() if s["body"] is not None and not s["done"]
                    and now >= s["next"]]  # fmt: skip

    def sent(self, key: str) -> None:
        with self.lock:
            state = self._job(key)
            state["done"], state["body"] = True, None

    def later(self, key: str, seconds: float, now: float) -> None:
        """Try the upload again after seconds; dropped after
        PREVIEW_UPLOAD_TRIES."""
        with self.lock:
            state = self._job(key)
            state["tries"] += 1
            state["next"] = now + seconds
            if state["tries"] >= PREVIEW_UPLOAD_TRIES:
                log.warning("plate preview of job %s not delivered after %d tries; dropped", key, state["tries"])
                state["done"], state["body"] = True, None

    def drop(self, key: str) -> None:
        self.sent(key)


def fetch_job_preview(ip: str, serial: str, access_code: str, entry: dict, ca_file: str | None, job: dict,
                      confirm=None, paths: list[str] | None = None) -> dict:  # fmt: skip
    """Connect to the printer's FTPS server and read the job's plate image
    (read_preview), within PREVIEW_TOTAL_TIMEOUT."""
    source = FtpsSource(ip, serial, access_code, entry, ca_file, time.monotonic() + PREVIEW_TOTAL_TIMEOUT, confirm)
    try:
        return read_preview(source, job.get("gcode_file") or "", job.get("subtask_name") or "", paths)
    finally:
        source.close()


# --- one printer, once or watching ---------------------------------------------


class Bridge:
    def __init__(self, serial: str, entry: dict, args, address=None):
        self.serial, self.entry, self.args = serial, entry, args
        self.state = AmsState()
        self.printer: Printer | None = None
        self.last_sync = 0.0
        self.tracker = PrintTracker()  # outlives reconnects, unlike self.state
        self.next_flush = 0.0
        # Where to reach the printer on each connect: what the network last
        # announced for it (`--all`), else the configured address.
        self.address = address or (lambda: self.entry["ip"])
        self.stop = threading.Event()  # `--all` stops a printer taken off the account
        # Each job's plate image, read from the printer's FTPS server.
        self.previews = PreviewFetcher(self._fetch_preview) if preview_enabled(args) else None
        self.progress = ProgressReporter(lambda key, body: put_job_progress(self.entry["printer_id"], key, body))
        self.loads = LoadDetector()  # filament loads outside a print; outlives reconnects, reset on each

    def connect(self) -> None:
        printer = Printer(self.address(), self.serial)
        printer.open_tls(self.args.ca_file)
        try:
            trust_certificate(printer, self.entry, self.args)
            code = access_code_for(self.entry, self.serial, self.args.env_code_allowed, sys.stdin.isatty())
            printer.login(code)
            printer.ask_full_state()
        except BaseException:
            printer.close()
            raise
        self.printer = printer
        self.state = AmsState()
        self.loads.reset()
        if printer.ip != self.entry.get("ip"):
            # The pinned certificate and the access code both checked out at
            # the new address, so it is the printer: remember where it is.
            log.warning("printer %s is now at %s", self.serial, printer.ip)
            update_printer_entry(self.serial, ip=printer.ip)
            self.entry["ip"] = printer.ip

    def wait_for_snapshot(self) -> None:
        deadline = time.monotonic() + CONNECT_TIMEOUT
        version_grace = None
        while time.monotonic() < deadline:
            msg = self.printer.read_message(deadline - time.monotonic())
            if msg is not None:
                self.state.apply(msg)
                self.loads.observe(msg, self.state)
            if self.state.complete:
                if self.state.models:
                    return
                version_grace = version_grace or time.monotonic() + 3
                if time.monotonic() >= version_grace:
                    return
        if not self.state.complete:
            raise TimeoutError("the printer sent no full AMS status; is an AMS connected and LAN access on?")

    def sync(self) -> list[dict]:
        body = self.state.report(self.args.ams_model or self.entry.get("ams_model") or DEFAULT_AMS_MODEL)
        if self.args.dry_run:
            print(json.dumps(body, indent=2))
            return []
        slots = post_report(self.entry["printer_id"], body).get("slots", [])
        self.state.synced()
        self.last_sync = time.monotonic()
        for slot in slots:
            log.info("slot %s: %s", slot.get("slot_index"), slot.get("status"))
            if slot.get("status") == "auto_assigned":
                print(
                    f"slot {slot['slot_index'] + 1}: matched automatically; undo on the printer page if it is wrong",
                    file=sys.stderr,
                )
            elif slot.get("status") == "needs_confirmation" and not self.args.ask:
                print(
                    f"slot {slot['slot_index'] + 1}: pick its spool on the printer page or run --ask", file=sys.stderr
                )
        return slots

    def push(self, slots: list[dict]) -> None:
        if not self.args.push or self.printer is None:
            return
        for slot, cmd in pushes_for(self.state, slots, self.args.push_k):
            log.warning("setting tray %d: %s", slot + 1, json.dumps(cmd["print"], sort_keys=True))
            self.printer.request(cmd)

    def once(self) -> None:
        if self.args.from_file:
            path = pathlib.Path(self.args.from_file)
            data = json.loads(path.read_text())
            if isinstance(data, dict) and data.get("format") == CAPTURE_FORMAT:
                apply_capture(self.state, data)
            else:
                self.state.apply(data)
            self.state.observed_at = datetime.datetime.fromtimestamp(path.stat().st_mtime, datetime.timezone.utc)
            if not self.state.complete:
                raise ProtocolError(f"{self.args.from_file} is not a full pushall report")
            self.sync()
            return
        self.connect()
        try:
            self.wait_for_snapshot()
            slots = self.sync()
            if self.args.ask and sys.stdin.isatty() and ask_for_spools(self.entry["printer_id"], slots):
                slots = self.sync()
            self.push(slots)
            self.drain_replies()
        finally:
            self.printer.close()

    def drain_replies(self, seconds: float = 3.0) -> None:
        """Read briefly after a write, so a refusal is reported."""
        if not self.args.push:
            return
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            msg = self.printer.read_message(deadline - time.monotonic())
            if msg is not None:
                report_refusals(msg)
                self.state.apply(msg)

    def watch(self, events: bool = True) -> None:
        # The website's Test button and the update notice run beside the MQTT
        # loop on the account's event stream; a daemon thread, so Ctrl-C ends
        # both. `--all` runs one stream for every printer, so passes False.
        if events and not self.args.dry_run:
            start_events()
        backoff = 5.0
        while not self.stop.is_set():
            try:
                self.connect()
                self.wait_for_snapshot()
                self.follow_print()
                self.push(self.sync())
                backoff = 5.0
                self.loop()
            except Backoff as exc:
                self.stop.wait(exc.seconds)
            except (CertificateMismatch, CertificateNotTrusted, PermissionError):
                raise
            except (OSError, ProtocolError, ld.HTTPError, urllib.error.URLError) as exc:
                if isinstance(exc, ld.HTTPError) and exc.status == 410:
                    # The printer was archived on the website: reconnecting
                    # cannot help, so stop and say why.
                    print(f"{self.serial}: {server_message(exc)} Stopped following it.", file=sys.stderr)
                    return
                if isinstance(exc, ld.HTTPError) and exc.status == 401:
                    # Relinking saves a new token, which the next try reads.
                    backoff = MAX_BACKOFF
                    print(f"{self.serial}: {ld.rejected_token_message()}; trying again in {backoff:.0f} s",
                          file=sys.stderr)  # fmt: skip
                else:
                    print(f"{self.serial}: {exc}; reconnecting in {backoff:.0f} s", file=sys.stderr)
                self.stop.wait(backoff)
                backoff = min(backoff * 2, MAX_BACKOFF)
            finally:
                if self.printer:
                    self.printer.close()

    def follow_print(self) -> None:
        """Report the job's start and end (docs/contracts/print-events.md),
        and read its plate preview: once as it starts, once more as it ends
        when that failed."""
        for event in self.tracker.observe(self.state):
            log.info("print %s: %s", event["task_id"], event["state"])
            self.schedule_preview(event)
        self.flush_events()
        self.flush_previews()

    def schedule_preview(self, event: dict) -> None:
        if self.previews is None or self.printer is None or not event.get("task_id"):
            return
        try:
            code = access_code_for(self.entry, self.serial, getattr(self.args, "env_code_allowed", False), False)
        except PermissionError:
            return
        job = {
            "ip": self.printer.ip,
            "code": code,
            "gcode_file": event.get("gcode_file") or "",
            "subtask_name": event.get("subtask_name") or "",
            "mapping": event.get("mapping"),
        }
        self.previews.schedule(event["task_id"], job)

    def _fetch_preview(self, job: dict) -> dict:
        got = fetch_job_preview(
            job["ip"], self.serial, job["code"], dict(self.entry), getattr(self.args, "ca_file", None), job
        )
        log.info("plate preview: %s from %s, %d bytes", got["member"], got["path"], len(got["png"]))
        body = preview_body(got["png"]) if got["png"] else {}
        grams = got.get("filament_g")
        if grams:
            body["filament_g"] = grams
            if job.get("mapping"):
                body["mapping"] = job["mapping"]
        return body

    def flush_previews(self) -> None:
        """Upload the previews read so far, each after its job's events are
        delivered (the server attaches it to the print its events bound)."""
        if self.previews is None:
            return
        now = time.monotonic()
        waiting = {e.get("task_id") for e in self.tracker.pending}
        saved = False
        for key, body in self.previews.ready(now):
            if key in waiting:
                continue
            if self.args.dry_run:
                print(
                    json.dumps(
                        {
                            "job_preview": {
                                "task_id": key,
                                "content_type": "image/png",
                                "bytes": len(base64.b64decode(body.get("data_b64", ""))),
                            }
                        }
                    )
                )
                self.previews.sent(key)
                continue
            # Through the outbox, after the job's saved events; one too big to
            # keep there, or with no outbox, is sent from memory below.
            if save_job_preview(self.entry["printer_id"], key, body):
                self.previews.sent(key)
                saved = True
                continue
            try:
                resp = put_job_preview(self.entry["printer_id"], key, body)
            except Backoff as exc:
                self.previews.later(key, exc.seconds, now)
                return
            except ld.HTTPError as exc:
                # 404: the job's print is not bound yet (its start not handled).
                if exc.status >= 500 or exc.status in (401, 404):
                    self.previews.later(key, 30, now)
                else:
                    log.warning("the server refused the plate preview of job %s (%s)", key, exc.status)
                    self.previews.drop(key)
                continue
            except (OSError, urllib.error.URLError, PermissionError, ld.InsecureServer) as exc:
                self.previews.later(key, 30, now)
                log.info("plate preview of job %s not delivered (%s); retrying", key, exc)
                continue
            self.previews.sent(key)
            if body.get("data_b64") and resp.get("saved") is False:
                log.info("job %s: the print keeps the preview it had", key)
        if saved:
            self.send_saved()

    def send_saved(self) -> None:
        """Send the outbox now, unless another process is at it or the last
        try asked to wait; the event stream's thread retries either way."""
        if time.monotonic() < self.next_flush:
            return
        result = ld.flush_outbox()
        for item, _, resp in result.sent:
            if item.get("kind") == "event" and isinstance(resp, dict) and resp.get("note"):
                print(f"{self.serial}: print {item.get('label')}: {resp['note']}", file=sys.stderr)
        if result.locked:
            ld.outbox_poke()  # the background flusher sends it once the other flush is done
        elif result.stopped:
            self.next_flush = time.monotonic() + max(30.0, result.retry_after)
            print(f"{self.serial}: {result.waiting} saved to send later ({result.stopped})", file=sys.stderr)

    def report_progress(self) -> None:
        """Hand the running job's progress to the reporter when it is due,
        once the job's start event is delivered (the server binds the job
        to a print on it)."""
        active = self.tracker.active
        if active is None:
            return
        key = active["key"]
        ready = all(e.get("task_id") != key for e in self.tracker.pending)
        gstate = str(self.state.job.get("gcode_state") or "").upper()
        body = self.progress.observe(key, gstate, self.state.job, ready=ready)
        if body is None:
            return
        if self.args.dry_run:
            print(json.dumps({"job_progress": {"task_id": key, **body}}))
            return
        self.progress.offer(key, body)

    def flush_events(self) -> None:
        """Save each new print event in the outbox before it is first sent,
        so a restart, an update or a crash cannot lose it, then send what is
        saved (ld.flush_outbox; the event stream's thread retries). Only when
        the outbox cannot be written are events sent from memory: a network
        error or a 429 keeps them for a later try, a refusal (4xx) drops that
        one event."""
        if not self.args.dry_run:
            while self.tracker.pending and save_print_event(self.entry["printer_id"], self.tracker.pending[0]):
                self.tracker.pending.pop(0)
            if not self.tracker.pending:
                self.send_saved()
                return
        if not self.tracker.pending or time.monotonic() < self.next_flush:
            return
        while self.tracker.pending:
            body = self.tracker.pending[0]
            if self.args.dry_run:
                print(json.dumps({"print_event": body}, indent=2))
                self.tracker.pending.pop(0)
                continue
            try:
                resp = post_print_event(self.entry["printer_id"], body)
            except Backoff as exc:
                self.next_flush = time.monotonic() + exc.seconds
                return
            except ld.HTTPError as exc:
                if exc.status >= 500 or exc.status == 401:
                    self.next_flush = time.monotonic() + 30
                    print(f"{self.serial}: print event not delivered ({exc.status}); retrying", file=sys.stderr)
                    return
                print(f"{self.serial}: the server refused print event {body['state']} ({exc.status})", file=sys.stderr)
                self.tracker.pending.pop(0)
                continue
            except (OSError, urllib.error.URLError) as exc:
                self.next_flush = time.monotonic() + 30
                print(f"{self.serial}: print event not delivered ({exc}); retrying", file=sys.stderr)
                return
            self.tracker.pending.pop(0)
            if resp.get("note"):
                print(f"{self.serial}: print {body['state']}: {resp['note']}", file=sys.stderr)

    def flush_loads(self) -> None:
        """Save each filament load the detector settled in the outbox, then
        send it; one the outbox cannot hold is sent once from memory, and
        dropped with a log line when that fails (it is an estimate: the next
        weighing finds the filament anyway)."""
        self.loads.tick(time.time(), self.state)
        saved = False
        while self.loads.ready:
            body = self.loads.ready.pop(0)
            log.info("filament load into slot %s", body["slot"])
            if self.args.dry_run:
                print(json.dumps({"filament_load": body}, indent=2))
                continue
            if save_filament_load(self.entry["printer_id"], body):
                saved = True
                continue
            try:
                post_filament_load(self.entry["printer_id"], body)
            except (Backoff, ld.HTTPError, OSError, urllib.error.URLError, PermissionError, ld.InsecureServer) as exc:
                print(f"{self.serial}: filament load into slot {body['slot']} not delivered ({exc}); dropped",
                      file=sys.stderr)  # fmt: skip
        if saved:
            self.send_saved()

    def loop(self) -> None:
        # Reconnect hourly for a fresh pushall: a delta never says that a unit
        # was unplugged, a full snapshot does. Once an hour is far under the
        # every-five-minutes limit a P1P is said to tolerate.
        started = time.monotonic()
        while time.monotonic() - started < RESNAPSHOT and not self.stop.is_set():
            self.printer.ping_if_due()
            msg = self.printer.read_message(1.0)
            if msg is not None:
                report_refusals(msg)
                self.state.apply(msg)
                self.loads.observe(msg, self.state)
                self.follow_print()
            elif self.tracker.pending:
                self.flush_events()
            else:
                self.flush_previews()
            self.report_progress()
            self.flush_loads()
            now = time.monotonic()
            settled = self.state.changed_at is not None and self.state.changed_at > self.last_sync
            if settled and now - self.state.changed_at >= DEBOUNCE or now - self.last_sync >= HEARTBEAT:
                self.push(self.sync())


def start_events() -> None:
    threading.Thread(
        target=ld.listen_events,
        args=(ld.script_name("layerdeck_ams.py"), VERSION),
        name="layerdeck-events",
        daemon=True,
    ).start()


# --- every printer of the account ---------------------------------------------
# `ams --all --watch` follows every Bambu Lab printer on the account, from
# GET /v1/bridge/printers, reread every few minutes: a printer added on the
# website, an address changed there, or a printer removed, is picked up
# without touching this computer. Each printer still needs its certificate
# trusted and its LAN access code typed once here (`ams setup`): the code
# never leaves this computer. Printers also announce themselves on the local
# network (SSDP on UDP 2021, as Bambu Studio finds them); the announced
# address wins over a configured one, and is kept once the pinned certificate
# and the access code check out there.

REFRESH_PRINTERS = 300  # seconds between rereads of the account's printers
DISCOVERY_PORT = 2021
DISCOVERY_FRESH = 3600  # an announcement is believed for this long
SETUP_LISTEN = 8  # seconds `ams setup` listens for announcements


def server_message(exc: ld.HTTPError) -> str:
    """The sentence the server answered an error with, else its body."""
    return str(exc.body.get("message", exc.body) if isinstance(exc.body, dict) else exc.body)


def fetch_printers() -> list[dict]:
    """The account's Bambu Lab printers: id, name, serial, local_ip, model."""
    cfg = ld.load_config()
    token = cfg.get("token")
    if not token:
        raise PermissionError(ld.not_linked_message())
    _, body = ld.request("GET", cfg.get("server", ld.DEFAULT_SERVER), "/v1/bridge/printers", token=token)
    if not isinstance(body, list):
        raise ProtocolError("the server's printer list is not a list")
    return [p for p in body if isinstance(p, dict) and p.get("id")]


def parse_announcement(data: bytes) -> tuple[str, str] | None:
    """(serial, address) from a Bambu Lab printer's SSDP announcement, or None.
    The address must be a private one: anything on the network can send this,
    and it only says where to try; the pinned certificate decides."""
    text = data[:4096].decode("utf-8", "replace")
    headers = {}
    for line in text.splitlines()[1:]:
        key, sep, value = line.partition(":")
        if sep:
            headers[key.strip().lower()] = value.strip()
    if not headers.get("nt", "").lower().startswith("urn:bambulab-com:device:3dprinter"):
        return None
    serial, address = headers.get("usn", ""), headers.get("location", "")
    try:
        ip = ipaddress.ip_address(address)
    except ValueError:
        return None
    if not SERIAL_SHAPE.match(serial) or not ip.is_private or ip.is_loopback or ip.is_multicast:
        return None
    return serial, str(ip)


class Discovery:
    """Listens for printers' announcements on the local network."""

    def __init__(self, port: int = DISCOVERY_PORT):
        self.port = port
        self.seen: dict[str, tuple[str, float]] = {}
        self.sock: socket.socket | None = None

    def open(self) -> bool:
        try:
            sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            if hasattr(socket, "SO_REUSEPORT"):
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEPORT, 1)
            sock.bind(("", self.port))
        except OSError as exc:
            # Bambu Studio on this computer may hold the port.
            log.warning("not listening for printer announcements on UDP %d: %s", self.port, exc)
            return False
        self.sock = sock
        return True

    def receive(self, seconds: float) -> None:
        deadline = time.monotonic() + seconds
        while self.sock is not None and (left := deadline - time.monotonic()) > 0:
            ready, _, _ = select.select([self.sock], [], [], left)
            if not ready:
                return
            try:
                data, _ = self.sock.recvfrom(4096)
            except OSError:
                return
            found = parse_announcement(data)
            if found:
                self.seen[found[0]] = (found[1], time.monotonic())

    def run(self, stop: threading.Event) -> None:
        while not stop.is_set() and self.sock is not None:
            self.receive(1.0)

    def address_of(self, serial: str) -> str | None:
        ip, at = self.seen.get(serial, ("", 0.0))
        return ip if ip and time.monotonic() - at < DISCOVERY_FRESH else None


def setup_missing(entry: dict | None) -> list[str]:
    """What keeps a printer from being synced unattended from this computer,
    in the order setup collects it; empty when nothing does."""
    entry = entry or {}
    out = []
    if not entry.get("ip"):
        out.append("its address on your network is not known")
    if not entry.get("printer_id"):
        out.append("its Layerdeck printer id is not known")
    if not (entry.get("cert_sha256") or entry.get("ca_file")):
        out.append("its certificate is not trusted yet")
    if not entry.get("access_code"):
        out.append("the access code was not entered")
    return out


def ready(entry: dict | None) -> bool:
    """Whether a printer can be synced unattended from this computer."""
    return not setup_missing(entry)


def merge_account(remote: list[dict]) -> dict[str, dict]:
    """Bring the config in line with the account: each printer with a serial
    (on the website, or matched here by its id) gets its id, name and, when
    the website has one, its address. Returns the account's printers by serial."""
    with _config_lock:
        cfg = ld.load_config()
        printers = printers_from_config(cfg)
        by_id = {e.get("printer_id"): serial for serial, e in printers.items() if e.get("printer_id")}
        out = {}
        for p in remote:
            serial = str(p.get("serial") or "").strip() or by_id.get(p["id"], "")
            if not SERIAL_SHAPE.match(serial):
                continue
            entry = printers.setdefault(serial, {})
            entry["printer_id"] = p["id"]
            entry["name"] = str(p.get("name") or "")
            if p.get("local_ip"):  # what the owner last said; an announcement still wins when connecting
                entry["ip"] = p["local_ip"]
            out[serial] = {**p, "serial": serial}
        ld.save_config(cfg)
        return out


def watch_all(args, stop: threading.Event | None = None, fetch=fetch_printers, discovery=None) -> int:
    """`ams --all --watch`: one thread per ready printer, the list reread
    every REFRESH_PRINTERS seconds. A printer that needs a person (setup, a
    changed certificate, a wrong access code) is said once and left until its
    entry changes."""
    stop = stop or threading.Event()
    if not args.dry_run:
        start_events()
    discovery = discovery if discovery is not None else Discovery()
    if discovery.sock is not None or discovery.open():
        threading.Thread(target=discovery.run, args=(stop,), name="layerdeck-discovery", daemon=True).start()
    running: dict[str, tuple[Bridge, threading.Thread]] = {}
    blocked: dict[str, str] = {}  # serial -> the entry it failed with
    said: set[str] = set()
    account: dict[str, dict] | None = None  # None until the server has answered once

    def follow(bridge: Bridge) -> None:
        try:
            bridge.watch(events=False)
        except (CertificateMismatch, CertificateNotTrusted, PermissionError) as exc:
            print(f"{bridge.serial}: {exc}", file=sys.stderr)
            blocked[bridge.serial] = json.dumps(bridge.entry, sort_keys=True)

    while not stop.is_set():
        try:
            account = merge_account(fetch())
        except (ld.HTTPError, urllib.error.URLError, OSError, ProtocolError, ld.InsecureServer) as exc:
            print(f"could not read your printers ({exc}); keeping the last list", file=sys.stderr)
        printers = printers_from_config(ld.load_config())
        # Offline from the start: follow what this computer already knows.
        wanted = set(account) if account is not None else {s for s, e in printers.items() if e.get("printer_id")}
        for serial in list(running):
            bridge, thread = running[serial]
            if serial not in wanted or not thread.is_alive():
                bridge.stop.set()
                running.pop(serial)
        for serial in sorted(wanted):
            entry = printers.get(serial, {})
            if serial in running:
                running[serial][0].entry.update(entry)  # a new address takes effect on the next connect
                continue
            if not ready(entry):
                if serial not in said:
                    name = entry.get("name") or serial
                    print(f"{name} ({serial}) is not set up on this computer: {'; '.join(setup_missing(entry))}. "
                          f"Run {ld.command_for('ams', 'setup')} in a terminal to finish", file=sys.stderr)  # fmt: skip
                    said.add(serial)
                continue
            if blocked.get(serial) == json.dumps(entry, sort_keys=True):
                continue
            blocked.pop(serial, None)
            bridge = Bridge(serial, dict(entry), args, address=_address(serial, discovery))
            thread = threading.Thread(target=follow, args=(bridge,), name=f"layerdeck-{serial}", daemon=True)
            running[serial] = (bridge, thread)
            thread.start()
            log.warning("following printer %s", serial)
        stop.wait(REFRESH_PRINTERS)
    for bridge, _ in running.values():
        bridge.stop.set()
    return 0


def _address(serial: str, discovery: Discovery):
    def address() -> str:
        found = discovery.address_of(serial)
        return found or ld.load_config().get("ams_printers", {}).get(serial, {}).get("ip", "")

    return address


def setup_main(argv: list[str], fetch=fetch_printers, discovery=None) -> int:
    """`ams setup`: set up every printer on the account that is not yet: find
    it (the website's address, or its announcement on the network), trust its
    certificate and take its access code, then sync it once."""
    parser = argparse.ArgumentParser(
        prog=ld.usage_prog("ams setup") or "layerdeck_ams.py setup",
        description="Set up the AMS sync for every Bambu Lab printer on your account: trust each printer's "
        "certificate and type its LAN access code once. The code stays on this computer.",
    )
    parser.add_argument("--no-discover", action="store_true", help="do not listen for printers on the network")
    args = parser.parse_args(argv)
    if not sys.stdin.isatty():
        print("ams setup asks questions: run it in a terminal", file=sys.stderr)
        return 2
    ld.terminal_section("Bambu Lab AMS setup", sys.stdout)
    try:
        remote = fetch()
    except PermissionError as exc:
        print(str(exc), file=sys.stderr)
        return 2
    except (ld.HTTPError, urllib.error.URLError, OSError, ProtocolError, ld.InsecureServer) as exc:
        print(f"could not read your printers: {exc}", file=sys.stderr)
        return 1
    discovery = discovery if discovery is not None else Discovery()
    if not args.no_discover and (discovery.sock is not None or discovery.open()):
        print(f"listening {SETUP_LISTEN} s for printers on your network…", file=sys.stderr)
        discovery.receive(SETUP_LISTEN)
    account = merge_account(remote)
    status = 0
    unfinished: list[str] = []
    for p in remote:
        if not any(a["id"] == p["id"] for a in account.values()):
            print(f"{p.get('name')}: no serial on its Layerdeck page; add it there (on the printer: Settings > Device)")
    for serial, p in account.items():
        name = p.get("name") or serial
        found = discovery.address_of(serial)
        if found:
            update_printer_entry(serial, ip=found)
        entry = printers_from_config(ld.load_config()).get(serial, {})
        if ready(entry):
            print(f"{name} ({serial}): already set up")
            continue
        if not entry.get("ip"):
            print(f"{name} ({serial}): no address. Turn it on, or add its local IP on its Layerdeck page")
            status = 1
            continue
        print(f"\n{name} ({p.get('model') or 'Bambu Lab'}, {serial}) at {entry['ip']}")
        code = main(["--serial", serial])
        # The account's address, name and id are saved before connecting;
        # the certificate and the access code only once the printer answers
        # and you accept and type them. Say plainly what is still missing.
        missing = setup_missing(printers_from_config(ld.load_config()).get(serial))
        if missing:
            print(f"{name} ({serial}) is not set up yet: {'; '.join(missing)}. "
                  f"Run {ld.command_for('ams', 'setup')} again to finish")  # fmt: skip
            unfinished.append(serial)
            status = code or 1
        if code == 130:  # Ctrl-C: stop here, not at the next printer's prompt
            print("setup stopped")
            return 130
    for serial, (ip, _) in sorted(discovery.seen.items()):
        if serial not in account:
            print(f"found printer {serial} at {ip}, which is not on your Layerdeck account: add it on the website")
    program = _ams_program(pathlib.Path(__file__).resolve())
    command = _shell_line([sys.executable, str(program), "service", "install", "--all", "--now"], sys.platform)
    if unfinished:
        print(f"\nOnce the printers above are set up, follow every printer in the background: {command}")
    elif sys.stdout.isatty():
        ld.terminal_section("Follow every printer in the background", sys.stdout)
        print(f"  {command}")
    else:
        print(f"\nTo follow every printer in the background: {command}")
    return status


# --- capturing a real report -------------------------------------------------
# `--capture FILE` records what a printer actually sends, so the hand-built
# fixture in testdata/ can be replaced by a real one. Everything that names
# the owner, the printer or a spool is replaced before the file is written;
# see redact() for the exact list.

CAPTURE_FORMAT = "layerdeck-ams-capture"
CAPTURE_SECONDS = 60
MAX_CAPTURE_SECONDS = 1800  # --capture-seconds: long enough to walk to the printer and load a spool
IPV4 = re.compile(r"(?<![\d.])(?:\d{1,3}\.){3}\d{1,3}(?![\d.])")
# Keys whose values are replaced wherever they appear, with the placeholder
# prefix. tag_uid and tray_uuid keep their length and stay hex, so a capture
# still parses as a report; all zeros (no tag) is kept, it means none.
REDACT_KEYS = {
    "sn": "SN",
    "serial": "SN",
    "dev_id": "SN",
    "ip": "IP",
    "ip_address": "IP",
    "ssid": "SSID",
    "mac": "MAC",
    "user_id": "USER",
    "subtask_name": "NAME",
    "gcode_file": "NAME",
}
REDACT_HEX_KEYS = {"tag_uid", "tray_uuid"}
# Written into every capture as its "redacted" list; keep it in step with
# Redactor and the README.
REDACTED = [
    'the printer serial, also inside longer strings, as "SERIAL"',
    'the LAN access code, wherever it appears, as "ACCESS-CODE"',
    'every dotted IPv4 address in any string, and the values of "ip" and "ip_address", as "IP-n"',
    'the values of "sn", "serial" and "dev_id" (printer and AMS unit serials) as "SN-n"',
    'the values of "ssid", "mac" and "user_id" as "SSID-n", "MAC-n", "USER-n"',
    'the job names in "subtask_name" and "gcode_file" as "NAME-n"',
    'every non-zero "tag_uid" and "tray_uuid" as a hex counter of the same length (all zeros, no tag, is kept)',
]


class Redactor:
    """Replaces identifying values by stable placeholders: the same value gets
    the same placeholder everywhere in one capture, so the file still shows
    which trays share a spool."""

    def __init__(self, serial: str, ips: list[str], access_code: str):
        self.serial, self.access_code = serial, access_code
        self.seen: dict[tuple[str, str], str] = {}
        self.counts: dict[str, int] = {}
        for ip in ips:
            if ip:
                self.placeholder("IP", ip)

    def placeholder(self, kind: str, value: str) -> str:
        key = (kind, value)
        if key not in self.seen:
            self.counts[kind] = self.counts.get(kind, 0) + 1
            n = self.counts[kind]
            if kind.startswith("HEX"):
                self.seen[key] = f"{n:0{len(value)}X}"[-len(value) :] if value else value
            else:
                self.seen[key] = f"{kind}-{n}"
        return self.seen[key]

    def text(self, value: str) -> str:
        if self.access_code:
            value = value.replace(self.access_code, "ACCESS-CODE")
        if self.serial:
            value = value.replace(self.serial, "SERIAL")
        return IPV4.sub(lambda m: self.placeholder("IP", m.group(0)), value)

    def __call__(self, value, key: str = ""):
        if isinstance(value, dict):
            return {k: self(v, k) for k, v in value.items()}
        if isinstance(value, list):
            return [self(v, key) for v in value]
        if key in REDACT_HEX_KEYS and isinstance(value, str):
            if not _nonzero(value):
                return value
            return self.placeholder(f"HEX-{key}", value.strip())
        if key in REDACT_KEYS and isinstance(value, (str, int)) and not isinstance(value, bool):
            if isinstance(value, int) or value.strip():
                return self.placeholder(REDACT_KEYS[key], str(value))
            return value
        if isinstance(value, str):
            return self.text(value)
        return value


def redact(capture: dict, serial: str, ips: list[str], access_code: str) -> dict:
    """The capture with everything in REDACTED replaced, and nothing else.
    The same value gets the same placeholder throughout."""
    out = Redactor(serial, ips, access_code)(capture)
    out["redacted"] = list(REDACTED)
    return out


def is_full_report(msg: dict) -> bool:
    pr = msg.get("print") if isinstance(msg, dict) else None
    ams = pr.get("ams") if isinstance(pr, dict) else None
    return isinstance(ams, dict) and isinstance(ams.get("ams"), list) and AmsState._is_full(ams["ams"], ams)


def record(bridge: Bridge, seconds: float = CAPTURE_SECONDS) -> dict:
    """Connect as a sync does, then keep every message: wait for the pushall
    reply (up to CONNECT_TIMEOUT), then `seconds` more of deltas."""
    bridge.connect()
    pushall, version, deltas = None, None, []
    started = time.monotonic()
    try:
        wait_until = started + CONNECT_TIMEOUT
        end = None
        while True:
            now = time.monotonic()
            if end is None and (pushall is not None or now >= wait_until):
                end = now + seconds
            if end is not None and now >= end:
                break
            bridge.printer.ping_if_due()
            msg = bridge.printer.read_message(min(1.0, (end or wait_until) - now))
            if msg is None:
                continue
            info = msg.get("info")
            if version is None and isinstance(info, dict) and info.get("command") == "get_version":
                version = msg
            elif pushall is None and is_full_report(msg):
                pushall = msg
            else:
                deltas.append({"t": round(time.monotonic() - started, 3), "message": msg})
    finally:
        bridge.printer.close()
    return {
        "format": CAPTURE_FORMAT,
        "version": 1,
        "script_version": VERSION,
        "captured_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "seconds": seconds,
        "pushall": pushall,
        "get_version": version,
        "deltas": deltas,
    }


def capture_to(bridge: Bridge, path: pathlib.Path, seconds: float = CAPTURE_SECONDS) -> dict:
    print(f"recording printer {bridge.serial} for {seconds:.0f} s after its full report…", file=sys.stderr)
    raw = record(bridge, seconds)
    code = bridge.entry.get("access_code") or (
        os.environ.get("LAYERDECK_ACCESS_CODE") if bridge.args.env_code_allowed else ""
    )
    out = redact(raw, bridge.serial, [bridge.entry.get("ip", "")], code or "")
    path.write_text(json.dumps(out, indent=2) + "\n")
    print(f"wrote {path.resolve()}", file=sys.stderr)
    if raw["pushall"] is None:
        print("the printer sent no full AMS report; the file holds only what it did send", file=sys.stderr)
    print(
        "The serial, IP addresses, access code, RFID tag ids and job names are replaced by placeholders. "
        "Please share this file with the Layerdeck maintainers (an issue or an email): it replaces the "
        "hand-built fixture script/testdata/ams2pro_pushall.json with a real report.",
        file=sys.stderr,
    )
    return out


def replay_loads_main(path: pathlib.Path) -> int:
    """--replay-loads: print the loads a capture holds, one JSON line each."""
    try:
        data = json.loads(path.read_text())
    except (OSError, ValueError) as exc:
        print(f"{path}: {exc}", file=sys.stderr)
        return 1
    if not isinstance(data, dict) or data.get("format") != CAPTURE_FORMAT:
        print(f"{path} is not a --capture file", file=sys.stderr)
        return 1
    loads = replay_loads(data)
    for body in loads:
        print(json.dumps(body, sort_keys=True))
    print(f"{len(loads)} filament load(s) outside a print", file=sys.stderr)
    return 0


def apply_capture(state: AmsState, data: dict) -> None:
    """Replay a capture into state: version, full report, then every delta."""
    for msg in (data.get("get_version"), data.get("pushall")):
        if isinstance(msg, dict):
            state.apply(msg)
    for delta in data.get("deltas") or []:
        if isinstance(delta, dict) and isinstance(delta.get("message"), dict):
            state.apply(delta["message"])


# --- running in the background ------------------------------------------------
# `service install|uninstall|status --serial SN` writes a per-user service that
# runs `ams --serial SN --watch`: a systemd user unit, a launchd agent, or a
# Task Scheduler task. Never root. The access code stays in the config file;
# the unit names only the config's path. Without --serial the service runs
# `listen` alone, for a computer with no AMS. `service restart` restarts every
# installed one, after an update.

SERVICE_PLATFORMS = ("linux", "darwin", "win32")
SERIAL_SHAPE = re.compile(r"^[A-Za-z0-9]{1,40}$")
LAUNCHD_PREFIX = "app.layerdeck"


def platform_key(platform: str) -> str:
    if platform.startswith("linux"):
        return "linux"
    if platform in ("darwin", "win32"):
        return platform
    raise ValueError(f"no background service for platform {platform!r}; run --watch under your own supervisor")


_SERVICE_TOOL = {"linux": "systemctl", "darwin": "launchctl", "win32": "schtasks"}


def service_manager_note(platform: str = sys.platform) -> str | None:
    """Why this computer cannot run a background service, or None when it
    can: the service manager is missing, or (Linux) there is no systemd user
    session to talk to, as in a container or over a login without one."""
    try:
        key = platform_key(platform)
    except ValueError as exc:
        return str(exc)
    tool = _SERVICE_TOOL[key]
    if shutil.which(tool) is None:
        return f"no background service here: {tool} is not on this computer"
    if key == "linux":
        try:
            proc = subprocess.run(
                ["systemctl", "--user", "show-environment"], capture_output=True, text=True, timeout=10, check=False
            )
        except (OSError, subprocess.SubprocessError):
            proc = None
        if proc is None or proc.returncode != 0:
            return "no background service here: there is no systemd user session (a container, or a login without one)"
    return None


def by_hand(serial: str | None = None, every: bool = False, program: pathlib.Path | None = None) -> str:
    """The command that does in a terminal what the service would do."""
    if every:
        return ld.command_for("ams", "--all", "--watch", program=program)
    if serial:
        return ld.command_for("ams", "--serial", serial, "--watch", program=program)
    return ld.command_for("listen", program=program)


def _ams_program(module: pathlib.Path) -> pathlib.Path:
    # zipapp modules have the archive itself as their parent.
    return module.parent if zipfile.is_zipfile(module.parent) else module


def entry_points(
    serial: str | None, listen: bool, here: pathlib.Path | None = None, every: bool = False
) -> dict[str, list[str]]:
    """The programs a service runs, by job name: the AMS watch of one printer
    (or with every, of the account's printers), and with listen (or with
    neither, alone) the print script's event stream. Inside layerdeck.pyz the
    archive itself is the program."""
    here = (here or pathlib.Path(__file__)).resolve()
    program = _ams_program(here)
    bundled = program != here
    ams = [str(program), "ams"] if bundled else [str(program)]
    jobs = {}
    if every:
        jobs["ams"] = [*ams, "--all", "--watch"]
    elif serial:
        jobs["ams"] = [*ams, "--serial", serial, "--watch"]
    if listen or not (serial or every):
        jobs["listen"] = [str(program), "listen"] if bundled else [str(here.parent / "layerdeck_print.py"), "--listen"]
    return jobs


def _systemd_arg(arg: str) -> str:
    escaped = arg.replace("%", "%%").replace("$", "$$")
    if re.search(r'[\s"\'\\;]', escaped) or not escaped:
        escaped = '"' + escaped.replace("\\", "\\\\").replace('"', '\\"') + '"'
    return escaped


def _job_name(job: str, serial: str | None) -> str:
    if job == "ams":
        return f"layerdeck-ams-{serial}" if serial else "layerdeck-ams-all"
    return f"layerdeck-listen-{serial}" if serial else "layerdeck-listen"


SERVICE_GLOB = "layerdeck-*"


def systemd_user_dirs(home: pathlib.Path) -> list[pathlib.Path]:
    """Where a systemd user unit of ours may be, the first match winning as it
    does for systemd: ~/.config/systemd/user, then $XDG_DATA_HOME/systemd/user
    (written when the first cannot be)."""
    data = os.environ.get("XDG_DATA_HOME", "")
    data_home = pathlib.Path(data) if os.path.isabs(data) else home / ".local" / "share"
    return [home / ".config" / "systemd" / "user", data_home / "systemd" / "user"]


def managed_outside(path: pathlib.Path) -> bool:
    """A service file Layerdeck did not write and must not replace or delete:
    a symlink (home-manager and nix-darwin link into /nix/store, a package may
    link its own) or a file this user cannot write. Layerdeck only ever writes
    regular files."""
    try:
        return path.is_symlink() or (path.exists() and not os.access(path, os.W_OK))
    except OSError:
        return True


def installed_services(platform: str, home: pathlib.Path) -> list[str]:
    """The names of the Layerdeck services installed for this user: the files
    `service install` wrote, and same-named ones managed outside Layerdeck
    (see managed_outside), so nothing installs a second copy beside them."""
    platform = platform_key(platform)
    if platform == "linux":
        found = {p.stem for d in systemd_user_dirs(home) for p in d.glob(f"{SERVICE_GLOB}.service")}
        return sorted(found)
    if platform == "darwin":
        found = (home / "Library" / "LaunchAgents").glob(f"{LAUNCHD_PREFIX}.{SERVICE_GLOB}.plist")
        return sorted(p.stem[len(LAUNCHD_PREFIX) + 1 :] for p in found)
    return sorted(p.stem for p in (home / "AppData" / "Local" / "Layerdeck").glob(f"{SERVICE_GLOB}.xml"))


def restart_commands(platform: str, names: list[str], uid: int = 0, own: str = "") -> list[list[str]]:
    """The commands that restart the named services where they run. systemd
    takes them in one call that only queues the restarts, so a service
    restarting itself still restarts the rest; launchd's own job goes last."""
    platform = platform_key(platform)
    if not names:
        return []
    if platform == "linux":
        # One unknown unit fails the whole call, and a unit written without
        # --now is unknown until a reload.
        return [
            ["systemctl", "--user", "daemon-reload"],
            ["systemctl", "--user", "try-restart", "--no-block", *(f"{n}.service" for n in names)],
        ]
    if platform == "darwin":
        labels = sorted((f"{LAUNCHD_PREFIX}.{n}" for n in names), key=lambda label: label == own)
        return [["launchctl", "kickstart", "-k", f"gui/{uid}/{label}"] for label in labels]
    out = []
    for n in names:
        out += [["schtasks", "/End", "/TN", f"Layerdeck {n}"], ["schtasks", "/Run", "/TN", f"Layerdeck {n}"]]
    return out


def service_location(
    platform: str, name: str, home: pathlib.Path, uid: int = 0
) -> tuple[pathlib.Path, list[list[str]]]:
    """Where a service's file is, and the commands that stop and remove it."""
    platform = platform_key(platform)
    if platform == "linux":
        paths = [d / f"{name}.service" for d in systemd_user_dirs(home)]
        path = next((p for p in paths if p.is_symlink() or p.exists()), paths[0])
        return path, [["systemctl", "--user", "disable", "--now", f"{name}.service"]]
    if platform == "darwin":
        path = home / "Library" / "LaunchAgents" / f"{LAUNCHD_PREFIX}.{name}.plist"
        return path, [["launchctl", "bootout", f"gui/{uid}", str(path)]]
    task = f"Layerdeck {name}"
    path = home / "AppData" / "Local" / "Layerdeck" / f"{name}.xml"
    return path, [["schtasks", "/End", "/TN", task], ["schtasks", "/Delete", "/TN", task, "/F"]]


def service_files(
    platform: str,
    serial: str | None,
    python: str,
    jobs: dict[str, list[str]],
    home: pathlib.Path,
    config: pathlib.Path,
    user: str = "",
    uid: int = 0,
) -> list[dict]:
    """What `service install` writes, per job: path, content, and the commands
    that enable, disable and query it. Pure, so each platform is tested."""
    platform = platform_key(platform)
    out = []
    for job, args in jobs.items():
        name = _job_name(job, serial)
        if job != "ams":
            what = "Layerdeck event stream (print script)"
        else:
            what = f"Layerdeck AMS sync for printer {serial}" if serial else "Layerdeck AMS sync for every printer"
        argv = [python, *args]
        path, disable = service_location(platform, name, home, uid)
        if platform == "linux":
            content = (
                "[Unit]\n"
                f"Description={what}\n"
                "After=network-online.target\n"
                "Wants=network-online.target\n"
                "\n"
                "[Service]\n"
                "Type=simple\n"
                f"ExecStart={' '.join(_systemd_arg(a) for a in argv)}\n"
                f"Environment={_systemd_arg('LAYERDECK_CONFIG=' + str(config))}\n"
                "Environment=PYTHONUNBUFFERED=1\n"
                f"Environment={ld.SERVICE_ENV}=1\n"
                "Restart=on-failure\n"
                "RestartSec=60\n"
                "\n"
                "[Install]\n"
                "WantedBy=default.target\n"
            )
            unit = f"{name}.service"
            # restart, not enable --now: a unit already running would keep
            # its old definition and the old copy of the script.
            enable = [
                ["systemctl", "--user", "daemon-reload"],
                ["systemctl", "--user", "enable", unit],
                ["systemctl", "--user", "restart", unit],
            ]
            status = [["systemctl", "--user", "status", "--no-pager", unit]]
        elif platform == "darwin":
            label = f"{LAUNCHD_PREFIX}.{name}"
            logfile = str(home / "Library" / "Logs" / f"{name}.log")
            content = plistlib.dumps(
                {
                    "Label": label,
                    "ProgramArguments": argv,
                    "EnvironmentVariables": {
                        "LAYERDECK_CONFIG": str(config),
                        "PYTHONUNBUFFERED": "1",
                        ld.SERVICE_ENV: "1",
                    },
                    "RunAtLoad": True,
                    "KeepAlive": {"SuccessfulExit": False},
                    "ThrottleInterval": 60,
                    "StandardOutPath": logfile,
                    "StandardErrorPath": logfile,
                },
                sort_keys=True,
            ).decode()
            domain = f"gui/{uid}"
            enable = [["launchctl", "bootstrap", domain, str(path)]]
            status = [["launchctl", "print", f"{domain}/{label}"]]
        else:
            task = f"Layerdeck {name}"
            pythonw = pathlib.PureWindowsPath(python).with_name("pythonw.exe")
            exe = str(pythonw) if pathlib.Path(str(pythonw)).exists() else python
            content = _task_xml(what, user, exe, subprocess.list2cmdline(args))
            enable = [["schtasks", "/Create", "/TN", task, "/XML", str(path), "/F"], ["schtasks", "/Run", "/TN", task]]
            status = [["schtasks", "/Query", "/TN", task, "/V", "/FO", "LIST"]]
        out.append(
            {
                "job": job,
                "name": name,
                "path": path,
                "content": content,
                "enable": enable,
                "disable": disable,
                "status": status,
            }
        )
    return out


_MANAGER = {"linux": "home-manager or a system package", "darwin": "nix-darwin, home-manager or a system package"}
_UNWRITABLE = {errno.EACCES, errno.EPERM, errno.EROFS}


def _start_commands(platform: str, name: str, path: pathlib.Path, uid: int) -> list[list[str]]:
    """What starts (or restarts) a service file Layerdeck did not write."""
    key = platform_key(platform)
    if key == "linux":
        return [["systemctl", "--user", "daemon-reload"], ["systemctl", "--user", "restart", f"{name}.service"]]
    if key == "darwin":
        try:
            label = str(plistlib.loads(path.read_bytes()).get("Label") or f"{LAUNCHD_PREFIX}.{name}")
        except (OSError, ValueError, AttributeError, plistlib.InvalidFileException):
            label = f"{LAUNCHD_PREFIX}.{name}"
        return [["launchctl", "kickstart", "-k", f"gui/{uid}/{label}"]]
    task = f"Layerdeck {name}"
    return [["schtasks", "/End", "/TN", task], ["schtasks", "/Run", "/TN", task]]


def _advice(platform: str, name: str, path: pathlib.Path, uid: int) -> str:
    if platform_key(platform) == "linux":
        return f"systemctl --user restart {name}"
    return _shell_line(_start_commands(platform, name, path, uid)[-1], platform)


def managed_message(platform: str, name: str, path: pathlib.Path, uid: int, deleting: bool = False) -> str:
    who = _MANAGER.get(platform_key(platform), "another program")
    if deleting:
        return (f"{path.name} is managed outside Layerdeck ({who}): {path}. Layerdeck will not delete it; "
                "remove it where it is configured")  # fmt: skip
    return (f"{path.name} is managed outside Layerdeck ({who}): {path}. Layerdeck will not replace it; "
            f"start it with: {_advice(platform, name, path, uid)}")  # fmt: skip


def _argv_of_exec_start(text: str) -> list[str]:
    """The arguments of a unit's ExecStart, from `systemctl show -p ExecStart
    --value` ({ path=… ; argv[]=python3 /x ams ; … }) or from the unit file."""
    found = re.search(r"argv\[\]=([^;]*)", text)
    if found:
        return found.group(1).split()
    found = re.search(r"^ExecStart=[-@:+!]*(.*)$", text, re.M)
    if not found:
        return []
    try:
        return shlex.split(found.group(1))
    except ValueError:
        return found.group(1).split()


def runs_program(platform: str, name: str, path: pathlib.Path, program: pathlib.Path, home: pathlib.Path) -> bool:
    """Whether a service file Layerdeck did not write runs this program (the
    layerdeck.pyz, or the script, this code is running from)."""
    key = platform_key(platform)
    argv: list[str] = []
    if key == "linux":
        try:
            shown = subprocess.run(
                ["systemctl", "--user", "show", "-p", "ExecStart", "--value", f"{name}.service"],
                capture_output=True,
                text=True,
                timeout=10,
                check=False,
            )
            argv = _argv_of_exec_start(shown.stdout if isinstance(shown.stdout, str) else "")
        except (OSError, subprocess.SubprocessError):
            argv = []
        if not argv:  # not loaded yet: read the file, expanding %h as systemd does
            try:
                argv = _argv_of_exec_start(path.read_text(errors="replace").replace("%h", str(home)))
            except OSError:
                argv = []
    elif key == "darwin":
        try:
            argv = [str(a) for a in plistlib.loads(path.read_bytes()).get("ProgramArguments") or []]
        except (OSError, ValueError, AttributeError, plistlib.InvalidFileException):
            argv = []
    for arg in argv:
        if arg == str(program):
            return True
        try:
            if os.path.isabs(arg) and pathlib.Path(arg).resolve() == program.resolve():
                return True
        except (OSError, RuntimeError):
            pass
    return False


def _run_steps(steps: list[list[str]], platform: str) -> bool:
    for cmd in steps:
        try:
            proc = subprocess.run(cmd, check=False)
        except OSError as exc:
            print(f"could not run `{_shell_line(cmd, platform)}`: {exc}", file=sys.stderr)
            return False
        if proc.returncode:
            print(f"`{_shell_line(cmd, platform)}` exited {proc.returncode}", file=sys.stderr)
            return False
    return True


def _install_managed(platform: str, f: dict, now: bool, uid: int, program: pathlib.Path, home: pathlib.Path) -> int:
    """`service install` met a service file managed outside Layerdeck: leave
    it, and with --now restart it when it runs this program."""
    name, path = f["name"], f["path"]
    print(managed_message(platform, name, path, uid), file=sys.stderr)
    if not now:
        return 0
    if not runs_program(platform, name, path, program, home):
        print(f"It does not run {program}, so Layerdeck leaves it alone. Point it at that program, or remove it "
              "where it is configured and run service install again.", file=sys.stderr)  # fmt: skip
        return 1
    if not _run_steps(_start_commands(platform, name, path, uid), platform):
        print(f"{name} did not start; start it with: {_advice(platform, name, path, uid)}", file=sys.stderr)
        return 1
    print(f"restarted {name}, which runs {program}")
    return 0


def _write_service_file(f: dict, key: str, home: pathlib.Path) -> pathlib.Path:
    """Write a service file where its service manager finds it, and return
    where. On Linux an unwritable ~/.config/systemd/user falls back to
    $XDG_DATA_HOME/systemd/user, which systemd also reads."""
    targets = [f["path"]]
    if key == "linux":
        fallback = systemd_user_dirs(home)[1] / f["path"].name
        if fallback != f["path"]:
            targets.append(fallback)
    for i, path in enumerate(targets):
        try:
            path.parent.mkdir(parents=True, exist_ok=True)
            if key == "win32":
                path.write_text(f["content"], encoding="utf-16")
            else:
                path.write_text(f["content"])
            return path
        except OSError as exc:
            if exc.errno not in _UNWRITABLE or i == len(targets) - 1:
                raise
    raise AssertionError("unreachable")


def _os_error_line(what: str, path: pathlib.Path, exc: OSError) -> str:
    return f"could not {what} {exc.filename or path}: [Errno {exc.errno}] {exc.strerror or exc}"


def _xml(value: str) -> str:
    return value.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")  # element text only


def _task_xml(what: str, user: str, exe: str, arguments: str) -> str:
    # The task runs as the signed-in user with least privilege, from logon,
    # restarting every minute after a failure. LAYERDECK_CONFIG cannot be set
    # in a task, so the default config location must be the one in use; the
    # install refuses otherwise.
    user_line = f"      <UserId>{_xml(user)}</UserId>\n" if user else ""
    return (
        '<?xml version="1.0" encoding="UTF-16"?>\n'
        '<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">\n'
        "  <RegistrationInfo>\n"
        f"    <Description>{_xml(what)}</Description>\n"
        "  </RegistrationInfo>\n"
        "  <Triggers>\n"
        "    <LogonTrigger>\n"
        "      <Enabled>true</Enabled>\n"
        f"{user_line}"
        "    </LogonTrigger>\n"
        "  </Triggers>\n"
        "  <Principals>\n"
        '    <Principal id="Author">\n'
        f"{user_line}"
        "      <LogonType>InteractiveToken</LogonType>\n"
        "      <RunLevel>LeastPrivilege</RunLevel>\n"
        "    </Principal>\n"
        "  </Principals>\n"
        "  <Settings>\n"
        "    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>\n"
        "    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>\n"
        "    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>\n"
        "    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>\n"
        "    <RestartOnFailure>\n"
        "      <Interval>PT1M</Interval>\n"
        "      <Count>999</Count>\n"
        "    </RestartOnFailure>\n"
        "  </Settings>\n"
        '  <Actions Context="Author">\n'
        "    <Exec>\n"
        f"      <Command>{_xml(exe)}</Command>\n"
        f"      <Arguments>{_xml(arguments)}</Arguments>\n"
        "    </Exec>\n"
        "  </Actions>\n"
        "</Task>\n"
    )


def _shell_line(cmd: list[str], platform: str) -> str:
    if platform_key(platform) == "win32":
        return subprocess.list2cmdline(cmd)
    return " ".join(shlex.quote(c) for c in cmd)


def service_main(argv: list[str], platform: str = sys.platform, ask=None) -> int:
    parser = argparse.ArgumentParser(
        prog=ld.usage_prog("service") or "layerdeck_ams.py service",
        description="Run the AMS sync, or without --serial only the link to the website, in the background as "
        "your own user: a systemd user unit on Linux, a launchd agent on macOS, a Task Scheduler task on "
        "Windows. Never needs root or admin. `restart` restarts every one installed, as an update does.",
    )
    parser.add_argument("action", choices=("install", "uninstall", "status", "restart"))
    which = parser.add_mutually_exclusive_group()
    which.add_argument("--serial", help="the printer to watch (configured already); without it, listen only")
    which.add_argument(
        "--all", action="store_true", help="every printer on your account (`setup` first); replaces per-printer ones"
    )
    parser.add_argument("--listen", action="store_true", help="also run the print script's event stream")
    parser.add_argument("--now", action="store_true", help="also run the enable (or disable) commands")
    parser.add_argument(
        "--linger",
        action="store_true",
        help="on Linux, keep it running while you are logged out (loginctl enable-linger) without asking",
    )
    args = parser.parse_args(argv)
    if args.serial is not None and not SERIAL_SHAPE.match(args.serial):
        print("--serial must be the printer's serial: letters and digits only", file=sys.stderr)
        return 2
    try:
        key = platform_key(platform)
    except ValueError as exc:
        print(exc, file=sys.stderr)
        return 2
    home = pathlib.Path.home()
    uid = os.getuid() if hasattr(os, "getuid") else 0

    program = _ams_program(pathlib.Path(__file__).resolve())
    if args.action == "restart":
        names = []
        for name in installed_services(platform, home):
            path = service_location(platform, name, home, uid)[0]
            if managed_outside(path) and not runs_program(platform, name, path, program, home):
                print(f"{managed_message(platform, name, path, uid)}. It does not run {program}, so it was left alone",
                      file=sys.stderr)  # fmt: skip
                continue
            names.append(name)
        own = os.environ.get("XPC_SERVICE_NAME", "")  # launchd names the job a process runs in
        for cmd in restart_commands(platform, names, uid, own):
            proc = subprocess.run(cmd, check=False)
            if proc.returncode:
                print(f"`{_shell_line(cmd, platform)}` exited {proc.returncode}", file=sys.stderr)
        if names:
            print(f"restarted {', '.join(names)}")
        return 0

    config = ld.config_path().resolve()
    if key == "win32" and os.environ.get("LAYERDECK_CONFIG"):
        print("a Windows task cannot carry LAYERDECK_CONFIG; unset it and use the default config", file=sys.stderr)
        return 2
    user = f"{os.environ.get('USERDOMAIN', '')}\\{os.environ.get('USERNAME', '')}".strip("\\") if key == "win32" else ""
    files = service_files(
        platform,
        args.serial,
        sys.executable,
        entry_points(args.serial, args.listen, every=args.all),
        home,
        config,
        user,
        uid,
    )

    if args.action == "install" and args.serial:
        missing = setup_missing(printers_from_config(ld.load_config()).get(args.serial))
        if missing:
            print(
                f"printer {args.serial} is not ready to run unattended: {'; '.join(missing)}. "
                f"Run `{ld.command_for('ams', '--serial', args.serial)}` once in a terminal first: it trusts the "
                "certificate and saves the access code in the config, where the service reads it.",
                file=sys.stderr,
            )
            return 2
    elif args.action == "install" and not ld.load_config().get("token"):  # listen alone, or --all
        print(ld.not_linked_message(), file=sys.stderr)
        return 2
    if args.action == "install" and args.now:
        note = service_manager_note(platform)
        if note:
            print(f"{note}. Run it by hand instead, and keep it running: {by_hand(args.serial, args.all)}",
                  file=sys.stderr)  # fmt: skip
            return 2
    if args.action == "install":
        ld.terminal_section("Background service", sys.stdout)
    status = 0
    started = False
    for f in files:
        path, steps = f["path"], {"install": f["enable"], "uninstall": f["disable"], "status": f["status"]}[args.action]
        managed = managed_outside(path)
        if args.action == "install" and managed:
            code = _install_managed(platform, f, args.now, uid, program, home)
            started = started or (args.now and code == 0)
            status = max(status, code)
            continue
        if args.action == "uninstall" and managed:
            print(managed_message(platform, f["name"], path, uid, deleting=True), file=sys.stderr)
            status = 1
            continue
        if args.action == "install":
            try:
                written = _write_service_file(f, key, home)
            except OSError as exc:
                print(_os_error_line("write the service file", path, exc), file=sys.stderr)
                return 1
            if written != path:
                print(f"{path.parent} cannot be written, so the service file went to {written}, "
                      "where systemd also looks")  # fmt: skip
                path = written
            print(f"  Service file  {path}" if sys.stdout.isatty() else f"wrote {path}", flush=True)
        elif args.action == "uninstall" and not args.now:
            print(f"after running the line below, delete {path}")
        elif args.action == "status":
            state = "managed outside Layerdeck" if managed else "present" if path.exists() else "not installed"
            print(f"{path}: {state}")
        if args.action == "status":
            for cmd in steps:
                try:
                    subprocess.run(cmd, check=False)
                except OSError as exc:
                    print(f"could not run `{_shell_line(cmd, platform)}`: {exc}", file=sys.stderr)
        elif args.now:
            if not _run_steps(steps, platform):
                return 1
            started = started or args.action == "install"
            if args.action == "uninstall" and path.exists():
                try:
                    path.unlink()
                except OSError as exc:
                    print(_os_error_line("delete", path, exc), file=sys.stderr)
                    return 1
                print(f"removed {path}")
        else:
            print("  " + " && ".join(_shell_line(cmd, platform) for cmd in steps))
    if args.action == "install" and args.all and args.now:
        # Two connections to one printer would each sync it; the printer
        # allows only a few LAN clients.
        for name in installed_services(platform, home):
            if re.fullmatch(r"layerdeck-ams-[A-Za-z0-9]+", name) and name != "layerdeck-ams-all":
                path, steps = service_location(platform, name, home, uid)
                if managed_outside(path):
                    print(f"{managed_message(platform, name, path, uid, deleting=True)}: beside the service for "
                          "every printer it syncs that printer a second time", file=sys.stderr)  # fmt: skip
                    continue
                for cmd in steps:
                    try:
                        subprocess.run(cmd, check=False)
                    except OSError:
                        pass
                try:
                    path.unlink(missing_ok=True)
                except OSError as exc:
                    print(_os_error_line("delete", path, exc), file=sys.stderr)
                    continue
                print(f"removed {name}: the service for every printer follows it now")
    if args.action == "install" and started and sys.stdout.isatty():
        print("  Background service started.")
    if args.action == "install" and key == "linux" and (started or not args.now):
        _offer_linger(started, args.linger, ask or ld.ask_yes_no)
    return status


def _offer_linger(started: bool, linger: bool, ask) -> None:
    """A systemd user service stops when its user logs out, unless lingering
    is on. Turn it on when asked to, or ask; otherwise say how."""
    hint = "To keep it running while you are logged out: loginctl enable-linger"
    if not started:
        print(hint)
        return
    try:
        state = subprocess.run(
            ["loginctl", "show-user", getpass.getuser(), "--property=Linger", "--value"],
            check=False,
            capture_output=True,
            text=True,
        )
    except OSError:  # no loginctl: not systemd-logind
        return
    if state.returncode != 0 or str(state.stdout).strip() != "no":
        return
    if not linger and not ask("Keep it running while you are logged out (loginctl enable-linger)?", True):
        print(hint)
        return
    try:
        done = subprocess.run(["loginctl", "enable-linger"], check=False).returncode == 0
    except OSError:
        done = False
    print("it keeps running while you are logged out" if done else f"could not turn lingering on. {hint}")


def _confirm_ftps(fingerprint: str) -> bool:
    print(f"The printer's FTPS server presents a certificate with sha256\n  {fingerprint}", file=sys.stderr)
    print("It is not the one pinned for its MQTT connection. Only accept it on a network you trust.", file=sys.stderr)
    return input("Trust it for reading plate previews? [y/N] ").strip().lower() in {"y", "yes"}


def preview_test(bridge: Bridge, out: pathlib.Path, path: str | None = None) -> int:
    """--preview-test: read the current job's plate preview (or the 3MF at
    path) from the printer, save it to out, and say what was found. Sends
    nothing to Layerdeck."""
    job: dict = {}
    if not path:
        bridge.connect()
        try:
            try:
                bridge.wait_for_snapshot()
            except TimeoutError:
                pass  # no AMS: the job fields may still have come
            job = dict(bridge.state.job)
        finally:
            bridge.printer.close()
        print(f"job: state {job.get('gcode_state')!r}, task_id {job.get('task_id')!r}, "
              f"subtask_name {job.get('subtask_name')!r}, gcode_file {job.get('gcode_file')!r}")  # fmt: skip
        if not job.get("subtask_name") and not job.get("gcode_file"):
            print("the printer names no job; start a print, or pass --preview-path /cache/NAME.gcode.3mf")
            return 1
    entry, args = bridge.entry, bridge.args
    code = access_code_for(entry, bridge.serial, args.env_code_allowed, sys.stdin.isatty())
    confirm = _confirm_ftps if sys.stdin.isatty() else None
    deadline = time.monotonic() + PREVIEW_TOTAL_TIMEOUT
    source = FtpsSource(entry["ip"], bridge.serial, code, entry, args.ca_file, deadline, confirm)
    try:
        got = read_preview(source, job.get("gcode_file") or "", job.get("subtask_name") or "", [path] if path else None)
    except PreviewError as exc:
        print(f"no preview: {exc}")
        for tried in exc.tried:
            print(f"  tried {tried}")
        for folder in ("/cache", "/"):
            try:
                names = source.listdir(folder)
            except (OSError, EOFError, ftplib.Error):
                names = []
            print(f"  {folder} holds {len(names)} entries: {', '.join(sorted(names)[:30]) or '-'}")
        return 1
    finally:
        source.close()
    if got.get("filament_g"):
        print(f"slicer grams by filament: {got['filament_g']}")
    if not got["png"]:
        print("no image on this plate")
        return 1
    out.write_bytes(got["png"])
    dims = png_size(got["png"])
    how = "ranged reads (REST)" if got["ranged"] else "a full download"
    print(f"read {got['member']} from {got['path']} ({got['size']} bytes) by {how}")
    print(f"saved {len(got['png'])} bytes" + (f", {dims[0]}x{dims[1]} px" if dims else "") + f" to {out}")
    return 0


def setup_logging(verbose: bool) -> None:
    logging.basicConfig(level=logging.INFO if verbose else logging.WARNING, format="%(asctime)s %(message)s")


def main(argv: list[str] | None = None) -> int:
    argv = list(sys.argv[1:] if argv is None else argv)
    if argv[:1] == ["service"]:
        return service_main(argv[1:])
    if argv[:1] == ["setup"]:
        return setup_main(argv[1:])
    parser = argparse.ArgumentParser(
        prog=ld.usage_prog("ams"),
        description=ld.usage_text(__doc__),
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument("--server", help="Layerdeck server URL (saved to the config)")
    parser.add_argument("--printer-ip", help="the printer's address on your network (saved)")
    parser.add_argument("--serial", help="the printer's serial; selects one printer when several are configured")
    parser.add_argument(
        "--all",
        action="store_true",
        help="follow every Bambu Lab printer on your account, as it changes (implies --watch); see `setup`",
    )
    parser.add_argument("--printer-id", help="the printer's id on Layerdeck (saved)")
    parser.add_argument("--ams-model", help=f"AMS model when the printer does not say (default {DEFAULT_AMS_MODEL})")
    parser.add_argument("--ca-file", help="Bambu's CA certificate, to verify the printer's certificate and serial")
    parser.add_argument(
        "--trust-new-cert", metavar="SHA256", help="trust a first-seen certificate with this fingerprint"
    )
    parser.add_argument("--repin", action="store_true", help="accept a changed printer certificate once")
    parser.add_argument(
        "--watch", action="store_true", help="stay connected, sync on every tray change, report print starts and ends"
    )
    parser.add_argument("--ask", action="store_true", help="pick the spool for trays Layerdeck cannot identify")
    parser.add_argument("--push", action="store_true", help="set each tray to the filament of the spool you chose")
    parser.add_argument("--push-k", action="store_true", help="experimental: also set your tuned pressure advance")
    parser.add_argument("--from-file", help="read a saved full MQTT report instead of the printer (needs --serial)")
    parser.add_argument("--dry-run", action="store_true", help="print what would be sent, send nothing")
    parser.add_argument(
        "--capture",
        metavar="FILE",
        help=f"record the printer's full report and {CAPTURE_SECONDS} s of changes to FILE, redacted, to share",
    )
    parser.add_argument(
        "--capture-seconds",
        type=int,
        metavar="N",
        help=f"with --capture: record N seconds of changes (up to {MAX_CAPTURE_SECONDS}), e.g. while you load a spool",
    )
    parser.add_argument(
        "--replay-loads",
        metavar="FILE",
        help="list the filament loads the bridge would report from a --capture file; sends nothing",
    )
    parser.add_argument(
        "--no-preview",
        action="store_true",
        help='do not read plate previews from the printer (or set "ams_preview": false in the config)',
    )
    parser.add_argument(
        "--preview-test",
        metavar="OUT.png",
        help="read the current job's plate preview from the printer over FTPS, save it to OUT.png, send nothing",
    )
    parser.add_argument(
        "--preview-path", metavar="PATH", help="with --preview-test: read this 3MF on the printer instead of the job's"
    )
    parser.add_argument("-v", "--verbose", action="store_true", help="log every slot")
    args = parser.parse_args(argv)
    setup_logging(args.verbose)
    if args.push_k:
        args.push = True

    if args.replay_loads:
        return replay_loads_main(pathlib.Path(args.replay_loads))
    if args.capture_seconds is not None and (not args.capture or not 1 <= args.capture_seconds <= MAX_CAPTURE_SECONDS):
        print(f"--capture-seconds goes with --capture and is 1 to {MAX_CAPTURE_SECONDS}", file=sys.stderr)
        return 2

    cfg = ld.load_config()
    if args.server:
        cfg["server"] = args.server
        ld.save_config(cfg)
    if args.serial and (args.printer_ip or args.printer_id or args.ams_model):
        if args.printer_id:
            try:
                args.printer_id = str(uuid.UUID(args.printer_id))
            except ValueError:
                print("--printer-id must be the printer's uuid from Layerdeck", file=sys.stderr)
                return 2
        update_printer_entry(args.serial, ip=args.printer_ip, printer_id=args.printer_id, ams_model=args.ams_model)
        cfg = ld.load_config()
    printers = printers_from_config(cfg)

    if args.all:
        if args.serial or args.from_file or args.capture or args.printer_ip or args.printer_id:
            print("--all follows the account's printers: no --serial, --printer-ip, --printer-id, "
                  "--from-file or --capture", file=sys.stderr)  # fmt: skip
            return 2
        args.env_code_allowed = False  # one LAYERDECK_ACCESS_CODE cannot be every printer's
        try:
            return watch_all(args)
        except KeyboardInterrupt:
            return 130

    if args.from_file and not args.serial:
        print("--from-file needs --serial: a saved report belongs to one printer", file=sys.stderr)
        return 2
    selected = [args.serial] if args.serial else sorted(printers)
    args.env_code_allowed = bool(args.serial)

    def configured(serial: str) -> bool:
        entry = printers.get(serial, {})
        if args.capture or args.preview_test:  # nothing goes to the server
            return bool(entry.get("ip"))
        return bool(entry.get("printer_id")) and (bool(args.from_file) or bool(entry.get("ip")))

    if args.capture and (len(selected) != 1 or args.from_file or args.watch):
        print("--capture records one printer: pass --serial, without --from-file or --watch", file=sys.stderr)
        return 2

    if args.preview_path and not args.preview_test:
        print("--preview-path goes with --preview-test", file=sys.stderr)
        return 2
    if args.preview_test and (len(selected) != 1 or args.from_file or args.watch or args.capture):
        print("--preview-test reads one printer: pass --serial, without --from-file, --watch or --capture",
              file=sys.stderr)  # fmt: skip
        return 2

    if not selected or not all(configured(s) for s in selected):
        print("configure a printer first: --serial SERIAL --printer-ip IP --printer-id UUID", file=sys.stderr)
        return 2
    if args.watch and len(selected) > 1:
        print("--watch follows one printer; pass --serial, or --all for every printer", file=sys.stderr)
        return 2

    status = 0
    for serial in selected:
        bridge = Bridge(serial, printers[serial], args)
        try:
            if args.preview_test:
                status = max(status, preview_test(bridge, pathlib.Path(args.preview_test), args.preview_path))
            elif args.capture:
                capture_to(bridge, pathlib.Path(args.capture), args.capture_seconds or CAPTURE_SECONDS)
            elif args.watch:
                bridge.watch()
            else:
                bridge.once()
        except KeyboardInterrupt:
            return 130
        except ld.HTTPError as exc:
            message = server_message(exc)
            if exc.status == 401:
                print(f"{serial}: {ld.rejected_token_message()}", file=sys.stderr)
            else:
                print(f"{serial}: the server answered {exc.status}: {message}", file=sys.stderr)
            status = 1
        except (OSError, ValueError, ConnectionError, urllib.error.URLError, Backoff, ftplib.Error, EOFError) as exc:
            print(f"{serial}: {exc}", file=sys.stderr)
            status = 1
    return status


if __name__ == "__main__":
    sys.exit(main())
