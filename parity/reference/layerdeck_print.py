#!/usr/bin/env python3
"""layerdeck_print.py — Layerdeck Material post-processing script.

Installed into Bambu Studio's or OrcaSlicer's post-processing hook. On every
slice it reads the filament usage comment lines the slicer already wrote at
the end of the G-code, hashes the toolpath, and posts a print record to your
Layerdeck server, with the plate thumbnail the slicer embedded at the head of
the file when there is one. When there is none (Bambu Studio writes none
for a Bambu printer) it draws a small picture of the toolpath instead, on
this machine. To name the print when the slicer hands it a temp file, it
reads the project's name, and the object and plate names, from the slicer's
own temp folder (Bambu Studio's origin.txt and autosave). It never reads
your models' geometry, and never modifies the G-code.

Python 3.8+, standard library only.

Usage (the slicer passes the G-code path as the only argument):
    layerdeck_print.py PATH.gcode
    layerdeck_print.py PATH.gcode --dry-run      # print the payload, post nothing
    layerdeck_print.py PATH.gcode --flush        # how much goes to purging, and how to cut it
    layerdeck_print.py PATH.gcode --preview OUT.png   # write the plate preview, post nothing
    layerdeck_print.py --listen                  # answer the website's Test button, check for updates
    layerdeck_print.py --link                    # link this machine to your account now
    layerdeck_print.py --server https://host --link   # another server than https://api.layerdeck.net
    layerdeck_print.py --verify FILE... [--site https://www.layerdeck.net]  # check a download's signature
    layerdeck_print.py outbox [flush | clear --rejected]   # what waits to be sent, and why

Configuration lives in ~/.config/layerdeck/config.json (override with
$LAYERDECK_CONFIG); the log is next to this script as layerdeck_print.log
(override with $LAYERDECK_LOG). Inside the slicer every failure exits 0 so a
failed upload never fails a slice. A print that could not be sent (offline, not
linked yet, a revoked token) waits in the outbox folder next to the config and
is sent by the next slice or a background service.
"""

from __future__ import annotations

import argparse
import array
import base64
import calendar
import contextlib
import dataclasses
import hashlib
import http.client
import io
import json
import logging
import math
import os
import pathlib
import re
import shlex
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import webbrowser
import zipfile
import zlib
from xml.etree import ElementTree

# Dotted integers. /downloads/versions.json lists the version the site serves;
# a running script compares it with this one. Raise it with every change.
VERSION = "1.6.12"
DEFAULT_SERVER = "https://api.layerdeck.net"
DEFAULT_SITE = "https://www.layerdeck.net"
# The Ed25519 public key (base64, 32 bytes) the site's releases are signed
# with. `--verify` checks a download against it; the AMS script uses this one.
# Empty until signing is switched on (docs/script-signing.md); from then on a
# download that does not carry its signature fails verification.
SIGNING_PUBLIC_KEY = "/SMmLNJE1WG8iiAJ3TZ0ygjhC0KTnV5Wo+2ZW3VtEIM="
TAIL_BYTES = 256 * 1024  # usage/config block sits at the end; a multi-filament config block is large
HEAD_SCAN_BYTES = 512 * 1024  # scan this far for the generator line: Bambu Studio writes base64 thumbnails first
HTTP_TIMEOUT = 15  # seconds; a slice must not hang on a dead server
LINK_POLL_INTERVAL = 5  # seconds between claim attempts under --link; 12/min stays under the claim limiter
DEFAULT_LINK_WAIT = 90  # seconds --link waits for browser approval

# Comment keys, as written by Bambu Studio 2.x and OrcaSlicer 2.x. Verified
# against script/testdata; if a fixture spells one differently, change this
# table. Bambu Studio 2.8 moved per-filament weight into the header and renamed
# it; older Bambu and Orca exports use the legacy footer key.
KEYS = {
    "used_g": {"filament used [g]", "total filament weight [g]"},
    "type": "filament_type",
    "vendor": "filament_vendor",
    "colour": "filament_colour",
    "extruder_colour": "extruder_colour",
    "name": "filament_settings_id",
    "printer_model": "printer_model",
    "nozzle": "nozzle_diameter",
}

# Flush settings, read for the waste estimate (and the filament size for the
# layer profile). Bambu Studio and OrcaSlicer
# write them in the config block at the end of the file.
FLUSH_KEYS = {
    "flush_volumes_matrix",
    "flush_multiplier",
    "flush_into_infill",
    "flush_into_objects",
    "flush_into_support",
    "filament_density",
    "filament_diameter",  # with the density: grams per mm for the layer profile
}

log = logging.getLogger("layerdeck")


# --- parsing -----------------------------------------------------------------


@dataclasses.dataclass
class GCodeInfo:
    engine: str = ""
    slicer_version: str = ""
    printer_model: str = ""
    nozzle_diameter_mm: float | None = None
    filament_used_g: list[float] = dataclasses.field(default_factory=list)
    filament_type: list[str] = dataclasses.field(default_factory=list)
    filament_vendor: list[str] = dataclasses.field(default_factory=list)
    filament_colour: list[str] = dataclasses.field(default_factory=list)
    filament_name: list[str] = dataclasses.field(default_factory=list)
    extruder_colour: list[str] = dataclasses.field(default_factory=list)
    flush: dict[str, str] = dataclasses.field(default_factory=dict)


def split_list(value: str) -> list[str]:
    """Split a per-filament comment value. Bambu Studio and OrcaSlicer use ';'
    inside the config block and ',' on the usage lines; values may be
    quoted."""
    value = value.strip()
    if not value:
        return []
    sep = ";" if ";" in value else ","
    return [part.strip().strip('"') for part in value.split(sep)]


def _comment_pairs(chunk: bytes):
    for raw in chunk.decode("utf-8", errors="replace").splitlines():
        line = raw.strip()
        if not line.startswith(";"):
            continue
        body = line[1:]
        if "=" in body:
            key, _, value = body.partition("=")
        elif ":" in body:
            key, _, value = body.partition(":")
        else:
            continue
        yield key.strip(), value.strip()


_ENGINE_RE = re.compile(r"(BambuStudio|OrcaSlicer|PrusaSlicer)\s+v?([\d.]+)", re.IGNORECASE)
_ENGINE_NAMES = {"bambustudio": "bambu_studio", "orcaslicer": "orca_slicer", "prusaslicer": "prusa_slicer"}


def parse_gcode(path: pathlib.Path) -> GCodeInfo:
    info = GCodeInfo()
    size = path.stat().st_size

    # Engine, version and current Bambu metadata are at the top. A fixed 4 KB
    # head misses the generator when a slicer embeds base64 plate thumbnails,
    # so keep a generous head scan.
    with path.open("rb") as f:
        head = f.read(HEAD_SCAN_BYTES)
    m = _ENGINE_RE.search(head.decode("utf-8", errors="replace"))
    if m:
        info.engine = _ENGINE_NAMES.get(m.group(1).lower(), m.group(1).lower())
        info.slicer_version = m.group(2)

    # Older Bambu and Orca exports put usage/config comments at the end. Scan
    # both regions so a recorded format change cannot silently erase metadata.
    with path.open("rb") as f:
        f.seek(max(0, size - TAIL_BYTES))
        tail = f.read()

    for key, value in (*_comment_pairs(head), *_comment_pairs(tail)):
        if key in KEYS["used_g"]:
            info.filament_used_g = [float(x) for x in split_list(value) if x]
        elif key == KEYS["type"]:
            info.filament_type = split_list(value)
        elif key == KEYS["vendor"]:
            info.filament_vendor = split_list(value)
        elif key == KEYS["colour"]:
            info.filament_colour = split_list(value)
        elif key == KEYS["name"]:
            info.filament_name = split_list(value)
        elif key == KEYS["extruder_colour"]:
            info.extruder_colour = split_list(value)
        elif key in FLUSH_KEYS:
            info.flush[key] = value
        elif key == KEYS["printer_model"]:
            info.printer_model = value
        elif key == KEYS["nozzle"]:
            try:
                info.nozzle_diameter_mm = float(split_list(value)[0])
            except (ValueError, IndexError):
                pass
    return info


_TOOL_RE = re.compile(rb"^\s*T(\d+)\b")


MAX_PROFILE_LAYERS = 20_000
# POST /v1/prints refuses a body over 1 MiB. A body larger than this is sent
# without its layer profiles, which can reach several MB on a tall print.
MAX_BODY_BYTES = 900_000
_M73_L_RE = re.compile(rb"^\s*M73\s+.*\bL(\d+)")
_LAYER_COMMENT_RE = re.compile(rb"^\s*;\s*(CHANGE_LAYER|LAYER_CHANGE)\s*$")
_MOVE_RE = re.compile(rb"^\s*G[0-3]\b")
_E_RE = re.compile(rb"\bE(-?\d*\.?\d+)")
_G92_E_RE = re.compile(rb"^\s*G92\b.*\bE(-?\d*\.?\d+)")
_EXTRUSION_MODE_RE = re.compile(rb"^\s*M8([23])\b")


def _has_m73_layers(path: pathlib.Path) -> bool:
    with path.open("rb") as f:
        return any(_M73_L_RE.match(line) for line in f)


def scan_toolpath(
    path: pathlib.Path,
) -> tuple[str, dict[tuple[int, int], int], dict[int, list[float]], dict[int, list[int]]]:
    """One pass over the file: the toolpath hash, how many times the print
    changes from filament i to filament j, the raw millimetres of filament each
    tool extruded on each layer, and the layer of each load of each tool.

    A change is a T<n> command; the first one loads the starting filament and
    is not a change. Bambu's own high tool numbers (T255 unload, T1000 and the
    like) are kept in the changes and dropped by the estimate, which knows how
    many filaments there are.

    A layer is `M73 L<n>` (Bambu Studio and OrcaSlicer write it for Bambu
    printers; it is what the printer reports as layer_num) when the file has
    any, otherwise each `; CHANGE_LAYER` / `;LAYER_CHANGE` comment.

    The per-layer lists (index 0 is everything before layer 1) all have the
    same length, the highest layer seen + 1, so a trailing layer with no
    extrusion is still on the axis. Extrusion is charged to the last tool
    T<n> with n < 256. T255 is deliberately kept as a tool (tool < 256): nothing is
    extruded after an unload, and a tool without usage grams in the slicer's own
    list never reaches a consumption, so a stray T255 entry is harmless. A
    "load" is a T<n> (n < 256) that is not already the loaded tool.

    A file with a layer above MAX_PROFILE_LAYERS has no profile: the lists come
    back empty (and nothing is recorded past the cap), never truncated."""
    by_m73 = _has_m73_layers(path)
    h = hashlib.sha256()
    changes: dict[tuple[int, int], int] = {}
    raw: dict[int, list[float]] = {}
    loads: dict[int, list[int]] = {}
    current = None
    loaded = None  # the last filament tool (n < 256): where extrusion is charged
    layer = 0
    last_layer = 0
    too_long = False
    relative = True
    last_e = 0.0
    with path.open("rb") as f:
        for line in f:
            if line.lstrip().startswith(b";"):
                if not by_m73 and _LAYER_COMMENT_RE.match(line):
                    layer += 1
                    last_layer = max(last_layer, layer)
                    too_long = too_long or layer > MAX_PROFILE_LAYERS
                continue
            h.update(line)
            if by_m73 and (m := _M73_L_RE.match(line)):
                layer = int(m.group(1))
                last_layer = max(last_layer, layer)
                too_long = too_long or layer > MAX_PROFILE_LAYERS
                continue
            if m := _EXTRUSION_MODE_RE.match(line):
                relative = m.group(1) == b"3"
                continue
            if m := _G92_E_RE.match(line):
                last_e = float(m.group(1))
                continue
            if _MOVE_RE.match(line) and (m := _E_RE.search(line.split(b";", 1)[0])):
                e = float(m.group(1))
                delta = e if relative else e - last_e
                if not relative:
                    last_e = e
                if loaded is not None and not too_long:
                    per = raw.setdefault(loaded, [])
                    per.extend([0.0] * (layer + 1 - len(per)))
                    per[layer] += delta
                continue
            m = _TOOL_RE.match(line)
            if not m:
                continue
            tool = int(m.group(1))
            if current is not None and tool != current:
                changes[(current, tool)] = changes.get((current, tool), 0) + 1
            current = tool
            if tool < 256 and tool != loaded:  # T1000, T65535 and the like are unloads
                loaded = tool
                if not too_long:
                    loads.setdefault(tool, []).append(layer)
    if too_long:
        raw, loads = {}, {}
    for per in raw.values():
        per.extend([0.0] * (last_layer + 1 - len(per)))
    return h.hexdigest(), changes, raw, loads


def layer_profile(
    raw: list[float],
    total_g: float,
    grams_per_mm: float | None = None,
    loads: list[int] | tuple[int, ...] = (),
) -> list[float] | None:
    """Cumulative grams at the end of each layer, ending at the slicer's own
    total, so a failed print is charged in the slicer's units. None when there
    is nothing to extrude or the file has more layers than the server accepts.

    The G1 E lines do not carry all of the slicer's grams: on Bambu the
    firmware does the colour-change flush itself (M620.10 ... L<len>), so that
    purge is in the slicer's total but not in the toolpath. When the grams per
    mm of this filament are known, the toolpath is converted to grams and the
    missing part (total_g minus those grams) is placed on the layers where
    this tool was loaded, split equally between its loads: that is where the
    flush happens. The last value is total_g rounded to 0.01 g, or the one
    before it when that is higher.

    Without grams_per_mm, without loads, or when the toolpath already holds
    the whole total (no deficit), the toolpath is scaled to total_g instead,
    which spreads any difference over all the layers."""
    if len(raw) > MAX_PROFILE_LAYERS + 1:
        return None
    clipped = [max(0.0, x) for x in raw]
    total = sum(clipped)
    if total <= 0:
        return None
    if grams_per_mm and grams_per_mm > 0 and loads:
        per_layer = [x * grams_per_mm for x in clipped]
        deficit = total_g - sum(per_layer)
        if deficit > 0:
            for layer in loads:
                per_layer[min(layer, len(per_layer) - 1)] += deficit / len(loads)
        else:
            per_layer = [x / total * total_g for x in clipped]
    else:
        per_layer = [x / total * total_g for x in clipped]
    out, run = [], 0.0
    for x in per_layer:
        run += x
        out.append(round(run, 2))
    # The rounding remainder goes on the last layer, never below the one before
    # it: a three-decimal total can round under the penultimate figure, and the
    # server rejects a profile that decreases.
    out[-1] = max(out[-2] if len(out) > 1 else 0, round(total_g, 2))
    return out


def gcode_hash(path: pathlib.Path) -> str:
    """SHA-256 of the non-comment lines. Slicers write a timestamp into the
    header on every slice; hashing it would make every re-slice a new print
    and the server's idempotency key would never repeat. The toolpath is what
    identifies a slice."""
    return scan_toolpath(path)[0]


# --- plate thumbnail ---------------------------------------------------------
#
# OrcaSlicer, PrusaSlicer and Bambu Studio (for a printer profile that asks for
# it) embed base64 plate thumbnails at the head of the G-code, before the
# first command:
#
#     ; thumbnail begin 300x300 12345
#     ; iVBORw0KGgo...
#     ; thumbnail end
#
# with "thumbnail_JPG" and "thumbnail_QOI" variants of the marker, often in
# several sizes. The server keeps one PNG or JPEG as the print's preview. QOI
# is skipped: no browser shows it.

MAX_PREVIEW_BYTES = 256 * 1024  # the server refuses a larger one
PREVIEW_MIN_SIDE = 128  # the smallest thumbnail at least this big is preferred
THUMBNAIL_SCAN_BYTES = 4 * 1024 * 1024  # several sizes of base64 stay well under this
_THUMB_BEGIN_RE = re.compile(rb"^;\s*thumbnail(?:_(PNG|JPG|QOI))?\s+begin\s+(\d+)x(\d+)\b", re.IGNORECASE)
_THUMB_END_RE = re.compile(rb"^;\s*thumbnail(?:_(?:PNG|JPG|QOI))?\s+end\b", re.IGNORECASE)
_PREVIEW_TYPES = {b"\x89PNG\r\n\x1a\n": "image/png", b"\xff\xd8\xff": "image/jpeg"}


@dataclasses.dataclass
class Thumbnail:
    kind: str  # "PNG", "JPG" or "QOI", as the begin marker named it
    width: int
    height: int
    data_b64: str


def read_thumbnails(path: pathlib.Path) -> list[Thumbnail]:
    """Every complete thumbnail block at the head of the file, in file order.
    Reading stops at the first G-code command or after THUMBNAIL_SCAN_BYTES;
    a block either cuts off is left out."""
    found: list[Thumbnail] = []
    current: Thumbnail | None = None
    parts: list[str] = []
    read = 0
    with path.open("rb") as f:
        for raw in f:
            read += len(raw)
            if read > THUMBNAIL_SCAN_BYTES:
                break
            line = raw.strip()
            if not line:
                continue
            if not line.startswith(b";"):
                break  # the first command: thumbnails come before it
            if current is None:
                m = _THUMB_BEGIN_RE.match(line)
                if m:
                    kind = (m.group(1) or b"PNG").decode().upper()
                    current, parts = Thumbnail(kind, int(m.group(2)), int(m.group(3)), ""), []
                continue
            if _THUMB_END_RE.match(line):
                current.data_b64 = "".join(parts)
                found.append(current)
                current = None
                continue
            parts.append(line[1:].strip().decode("ascii", errors="replace"))
    return found


def _preview_order(thumbs: list[Thumbnail]) -> list[Thumbnail]:
    """The PNG and JPEG thumbnails, best first: those at least
    PREVIEW_MIN_SIDE on their short side, smallest first, then the smaller
    ones, largest first."""
    usable = [t for t in thumbs if t.kind in ("PNG", "JPG")]
    big = sorted((t for t in usable if min(t.width, t.height) >= PREVIEW_MIN_SIDE), key=lambda t: t.width * t.height)
    small = sorted(
        (t for t in usable if min(t.width, t.height) < PREVIEW_MIN_SIDE), key=lambda t: -(t.width * t.height)
    )
    return big + small


def decode_preview(data_b64: str) -> tuple[str, bytes] | None:
    """The content type and bytes of one thumbnail, or None when it is not
    strict base64, is empty, is over MAX_PREVIEW_BYTES, or does not start
    like a PNG or a JPEG."""
    try:
        raw = base64.b64decode(data_b64, validate=True)
    except ValueError:
        return None
    if not raw or len(raw) > MAX_PREVIEW_BYTES:
        return None
    for magic, content_type in _PREVIEW_TYPES.items():
        if raw.startswith(magic):
            return content_type, raw
    return None


def preview(path: pathlib.Path) -> dict | None:
    """The print's preview as the payload carries it, {content_type,
    data_b64}, from the best thumbnail that decodes; None when there is none.
    Never raises: a missing preview must not stop the print being recorded."""
    try:
        for thumb in _preview_order(read_thumbnails(path)):
            decoded = decode_preview(thumb.data_b64)
            if decoded is None:
                log.info("skipping a %dx%d %s thumbnail that does not decode", thumb.width, thumb.height, thumb.kind)
                continue
            content_type, raw = decoded
            return {
                "content_type": content_type,
                "data_b64": base64.b64encode(raw).decode("ascii"),
                "kind": "thumbnail",
            }
    except Exception:  # noqa: BLE001 — the preview is decoration; the print is what matters
        log.exception("reading the plate thumbnail failed; the print is recorded without it")
    return None


# --- rendered preview --------------------------------------------------------
#
# Bambu Studio writes no thumbnail into the G-code for a Bambu printer (the
# plate image stays in the 3MF), and a printer without a storage card has no
# plate image the AMS bridge could read. Then the hook draws one itself: the
# extrusion moves, seen from the front right and above (a 2:1 dimetric view:
# u = x - y, v = (x + y) / 2 - z), each in its filament's colour. Drawing the
# moves in file order is a correct painter's order for that view: of two
# points on one line of sight the nearer one is always higher, so it is
# printed, and drawn, later.
#
# Only the model's outside is wanted. What the slicer marks (`; FEATURE:` in
# Bambu Studio, `;TYPE:` in OrcaSlicer, PrusaSlicer and Cura) as the purge
# line, the prime tower, skirt, brim, supports, ironing or infill hidden
# inside the walls is left out, and so is everything before the first layer
# change (the start G-code's prime line). A file without those markers is
# drawn whole.

RENDER_SIZE = 256  # pixels, square
RENDER_MAX_SEGMENTS = 300_000  # more than this are thinned, whole layers at a time
RENDER_MIN_SEGMENTS = 20  # fewer than this draws nothing
_RENDER_FALLBACK_RGB = (0x9A, 0x9A, 0x9A)  # a filament without a colour in the file
_RENDER_SHADES = 32  # brightness levels a colour is drawn in
_ARC_STEP_MM = 0.5  # an arc is drawn as chords about this long
# Bytes of G-code per drawn segment, low: walls and surfaces are about half
# of the moves, a move line is 25 to 40 bytes. It sets how many layers a big
# file is thinned to while it is read; render_png thins again if need be.
_BYTES_PER_MOVE = 48
_FEATURE_RE = re.compile(rb"^;\s*(?:FEATURE|TYPE):\s*(.*?)\s*$")
_LAYER_MARK_RE = re.compile(rb"^;\s*(?:CHANGE_LAYER|LAYER_CHANGE|LAYER:)")
_M620_RE = re.compile(rb"^M620\s+S(\d+)")
_G_MOVES = {b"G0": 0, b"G00": 0, b"G1": 1, b"G01": 1, b"G2": 2, b"G02": 2, b"G3": 3, b"G03": 3}

# What a feature is drawn as: not at all, as a wall (shaded by the way it
# faces) or as a flat surface (top, bottom, bridge: full brightness).
_SKIP, _WALL, _FLAT = 0, 1, 2
_SKIP_WORDS = (b"prime", b"wipe", b"skirt", b"brim", b"support", b"custom", b"purge", b"flush", b"ironing")
_HIDDEN_WORDS = (b"internal", b"sparse")  # Bambu and Orca infill inside the walls
_HIDDEN_NAMES = {b"fill", b"infill", b"solid infill"}  # Cura's FILL; PrusaSlicer's internal solid infill
_WALL_WORDS = (b"wall", b"perimeter", b"shell", b"overhang")


def _feature_class(name: bytes) -> int:
    n = name.strip().lower()
    if any(w in n for w in _SKIP_WORDS) or any(w in n for w in _HIDDEN_WORDS) or n in _HIDDEN_NAMES:
        return _SKIP
    if any(w in n for w in _WALL_WORDS):
        return _WALL
    return _FLAT


@dataclasses.dataclass
class Toolpath:
    """The extrusion moves worth drawing, compactly: five floats per segment
    (x0, y0, x1, y1, z) in `seg`, and the tool and feature class of each in
    `meta` (two bytes). `layers` holds the segment index at each layer
    change."""

    seg: array.array = dataclasses.field(default_factory=lambda: array.array("f"))
    meta: bytearray = dataclasses.field(default_factory=bytearray)
    layers: list[int] = dataclasses.field(default_factory=list)

    def __len__(self) -> int:
        return len(self.meta) // 2


def read_toolpath(path: pathlib.Path) -> Toolpath:
    """One streamed pass over the G-code: every extruding G0/G1/G2/G3 move
    (E increases) of a drawn feature, with the tool it was printed with.

    Positions follow G90/G91 and G92, the extruder M82/M83 and G92 E. The
    tool is the last T<n> or Bambu's M620 S<n> (n < 256; higher numbers are
    unloads). An arc (I/J form) becomes chords; an R-form arc its one chord.

    A layer is a `; CHANGE_LAYER` / `;LAYER_CHANGE` / `;LAYER:` comment. On a
    file big enough to be thinned anyway, only every k-th layer's walls are
    read (flat surfaces always are), so that about RENDER_MAX_SEGMENTS are
    kept. A move that is not drawn is not parsed either, unless it changes Z:
    the position it leaves is then unknown until a move gives both X and Y,
    and that move draws nothing."""
    tp = Toolpath()
    seg, meta, layers = tp.seg, tp.meta, tp.layers
    stride = max(1, math.ceil(path.stat().st_size / _BYTES_PER_MOVE / RENDER_MAX_SEGMENTS))
    x = y = z = e = 0.0
    abs_xyz, rel_e = True, False
    tool, cls = 0, _WALL
    layer, keep = 0, True
    draw = True  # what the current feature and layer give: whether its moves are drawn
    stale = False  # x, y (and an absolute e) were not followed through moves that are not drawn
    with path.open("rb") as f:
        for line in f:
            c = line[:1]
            if c == b" " or c == b"\t":
                line = line.lstrip()
                c = line[:1]
            if c == b"G":
                if not draw and abs_xyz and line[1:2] != b"9" and b"Z" not in line:
                    stale = True
                    continue
                cut = line.find(b";")
                parts = (line[:cut] if cut >= 0 else line).split()
                g = _G_MOVES.get(parts[0])
                if g is None:
                    head = parts[0]
                    if head == b"G90":
                        abs_xyz = True
                    elif head == b"G91":
                        abs_xyz = False
                    elif head == b"G92":
                        for t in parts[1:]:
                            k, v = t[:1], _num(t)
                            if v is None:
                                continue
                            if k == b"E":
                                e = v
                            elif k == b"X":
                                x = v
                            elif k == b"Y":
                                y = v
                            elif k == b"Z":
                                z = v
                    continue
                nx, ny, nz = x, y, z
                de = i = j = 0.0
                given = 0  # 1: X, 2: Y
                for t in parts[1:]:
                    k = t[0]
                    if k == 70:  # F: the most common word that is not a position
                        continue
                    try:
                        v = float(t[1:])
                    except ValueError:
                        continue
                    if k == 88:  # X
                        nx = v if abs_xyz else x + v
                        given |= 1
                    elif k == 89:  # Y
                        ny = v if abs_xyz else y + v
                        given |= 2
                    elif k == 69:  # E
                        if rel_e:
                            de = v
                        else:
                            de = v - e
                            e = v
                    elif k == 90:  # Z
                        nz = v if abs_xyz else z + v
                    elif k == 73:  # I
                        i = v
                    elif k == 74:  # J
                        j = v
                if stale:
                    stale = not (given == 3 and abs_xyz and (rel_e or de))
                elif draw and de > 0 and (nx != x or ny != y):
                    if g >= 2 and (i or j):
                        _arc(seg, meta, tool, cls, x, y, z, nx, ny, nz, i, j, g == 2)
                    else:
                        seg.extend((x, y, nx, ny, nz))
                        meta.append(tool)
                        meta.append(cls)
                x, y, z = nx, ny, nz
            elif c == b";":
                m = _FEATURE_RE.match(line)
                if m:
                    cls = _feature_class(m.group(1))
                elif _LAYER_MARK_RE.match(line):
                    layer += 1
                    keep = layer % stride == 0
                    if keep or layer == 1:  # everything before layer 1 is the start G-code
                        layers.append(len(meta) // 2)
                else:
                    continue
                draw = cls == _FLAT or (cls == _WALL and keep)
            elif c == b"T":
                digits = line[1:].split(None, 1)[0] if len(line) > 1 else b""
                if digits.isdigit() and int(digits) < 256:
                    tool = int(digits)
            elif c == b"M":
                if line.startswith(b"M83"):
                    rel_e = True
                elif line.startswith(b"M82"):
                    rel_e = False
                elif m := _M620_RE.match(line):
                    if int(m.group(1)) < 256:
                        tool = int(m.group(1))
    return tp


def _num(word: bytes) -> float | None:
    try:
        return float(word[1:])
    except ValueError:
        return None


def _arc(seg, meta, tool, cls, x, y, z, nx, ny, nz, i, j, clockwise) -> None:
    cx, cy = x + i, y + j
    r = math.hypot(i, j)
    a0 = math.atan2(-j, -i)
    sweep = math.atan2(ny - cy, nx - cx) - a0
    if clockwise:
        if sweep >= -1e-9:
            sweep -= 2 * math.pi
    elif sweep <= 1e-9:
        sweep += 2 * math.pi
    n = max(1, min(64, int(abs(sweep) * r / _ARC_STEP_MM) + 1))
    px, py = x, y
    for s in range(1, n + 1):
        if s == n:
            qx, qy, qz = nx, ny, nz
        else:
            a = a0 + sweep * s / n
            qx, qy, qz = cx + r * math.cos(a), cy + r * math.sin(a), z + (nz - z) * s / n
        seg.extend((px, py, qx, qy, qz))
        meta.append(tool)
        meta.append(cls)
        px, py = qx, qy


def _hex_rgb(value: str) -> tuple[int, int, int] | None:
    v = normalise_colour(value)
    if not _COLOUR_RE.match(v):
        return None
    return int(v[1:3], 16), int(v[3:5], 16), int(v[5:7], 16)


def _tool_colours(info: GCodeInfo) -> list[tuple[int, int, int]]:
    """The RGB of each tool: its filament_colour, else its extruder_colour,
    else grey. Never guessed from a name."""
    out = []
    for i in range(256):
        rgb = _hex_rgb(_at(info.filament_colour, i)) or _hex_rgb(_at(info.extruder_colour, i))
        out.append(rgb or _RENDER_FALLBACK_RGB)
    return out


def _segments_to_draw(tp: Toolpath) -> list[tuple[int, int]]:
    """The [start, end) segment ranges to draw: everything from the first
    layer change on, a layer to a range, thinned to about
    RENDER_MAX_SEGMENTS by keeping every k-th range and every one with a
    flat surface in it, so the top of each part is never lost. A file
    without layer marks is drawn whole, in ranges of 1000 segments."""
    n = len(tp)
    starts = sorted({s for s in tp.layers if s < n}) or list(range(0, n, 1000))
    bounds = [*starts, n]
    ranges = [(a, b) for a, b in zip(bounds, bounds[1:]) if b > a]
    total = sum(b - a for a, b in ranges)
    if total <= RENDER_MAX_SEGMENTS:
        return ranges
    stride = math.ceil(total / RENDER_MAX_SEGMENTS)
    flat = bytes([_FLAT])
    last = len(ranges) - 1
    return [
        (a, b)
        for k, (a, b) in enumerate(ranges)
        if k % stride == 0 or k == last or flat in tp.meta[2 * a + 1 : 2 * b : 2]
    ]


def render_png(tp: Toolpath, info: GCodeInfo, size: int = RENDER_SIZE, view: str = "iso") -> bytes | None:
    """The toolpath drawn as a size x size RGBA PNG on a transparent
    background, fitted to what is drawn with a margin, in the dimetric view
    ("iso") or from straight above ("top"); None when there are
    fewer than RENDER_MIN_SEGMENTS to draw: that is a cut or a test file, not
    a print, and its picture would be noise."""
    ranges = _segments_to_draw(tp)
    if sum(b - a for a, b in ranges) < RENDER_MIN_SEGMENTS:
        return None
    seg, meta = tp.seg, tp.meta
    iso = view == "iso"
    # Project once, keeping the bounds and the height range.
    proj = array.array("f")
    zs = array.array("f")
    order = array.array("l")
    umin = vmin = zmin = math.inf
    umax = vmax = zmax = -math.inf
    for a, b in ranges:
        for k in range(a, b):
            x0, y0, x1, y1, z = seg[5 * k : 5 * k + 5]
            if iso:
                u0, v0, u1, v1 = x0 - y0, (x0 + y0) / 2 - z, x1 - y1, (x1 + y1) / 2 - z
            else:
                u0, v0, u1, v1 = x0, -y0, x1, -y1
            proj.extend((u0, v0, u1, v1))
            zs.append(z)
            order.append(k)
            umin, umax = min(umin, u0, u1), max(umax, u0, u1)
            vmin, vmax = min(vmin, v0, v1), max(vmax, v0, v1)
            zmin, zmax = min(zmin, z), max(zmax, z)
    span = max(umax - umin, vmax - vmin, 1.0)
    width = max(1, min(8, round(0.5 * (size - 16) / span)))  # an extrusion line is about half a mm wide
    margin = 6 + width
    scale = (size - 2 * margin) / span
    ox = margin + ((size - 2 * margin) - (umax - umin) * scale) / 2 - umin * scale - width // 2
    oy = margin + ((size - 2 * margin) - (vmax - vmin) * scale) / 2 - vmin * scale - width // 2
    zr = zmax - zmin or 1.0
    # A wall line is drawn tall enough to reach the drawn layer below it, so
    # a thinned print still reads as solid.
    tall = width
    if iso:
        firsts = sorted({round(zs[i], 3) for i in _first_of_each(ranges)})
        gaps = sorted(b - a for a, b in zip(firsts, firsts[1:]) if b > a)
        if gaps:
            tall = max(width, min(4 * width, math.ceil(gaps[len(gaps) // 2] * scale)))
    colours = _tool_colours(info)
    lx, ly = -0.287, 0.958  # light from the upper left of the picture, as a unit vector in the bed's x/y
    cache: dict[tuple[int, int], bytes] = {}
    row = size * 4
    buf = bytearray(size * row)
    hi = size - width
    vhi = size - tall
    for idx, k in enumerate(order):
        u0, v0, u1, v1 = proj[4 * idx : 4 * idx + 4]
        tool, cls = meta[2 * k], meta[2 * k + 1]
        if cls == _WALL:
            if iso:
                x0, y0, x1, y1 = seg[5 * k : 5 * k + 4]
                dx, dy = x1 - x0, y1 - y0
                length = math.hypot(dx, dy) or 1.0
                nx, ny = dy / length, -dx / length
                if nx + ny < 0:  # the face turned towards the viewer
                    nx, ny = -nx, -ny
                light = 0.55 + 0.4 * max(0.0, nx * lx + ny * ly)
            else:
                light = 0.8
        else:
            light = 1.0
        light *= 0.78 + 0.22 * (zs[idx] - zmin) / zr  # higher is lighter
        level = min(_RENDER_SHADES - 1, int(light * _RENDER_SHADES))
        pix = cache.get((tool, level))
        if pix is None:
            f = (level + 0.5) / _RENDER_SHADES
            r, g, bl = colours[tool]
            pix = bytes((int(r * f), int(g * f), int(bl * f), 255)) * width
            cache[(tool, level)] = pix
        px0, py0 = u0 * scale + ox, v0 * scale + oy
        ddx, ddy = (u1 - u0) * scale, (v1 - v0) * scale
        steps = int(max(abs(ddx), abs(ddy))) + 1
        sx, sy = ddx / steps, ddy / steps
        span_bytes = 4 * width
        for s in range(steps + 1):
            xi = int(px0 + sx * s)
            yi = int(py0 + sy * s)
            xi = 0 if xi < 0 else hi if xi > hi else xi
            yi = 0 if yi < 0 else vhi if yi > vhi else yi
            o = yi * row + xi * 4
            for _ in range(tall):
                buf[o : o + span_bytes] = pix
                o += row
    return _png_rgba(size, size, buf)


def _first_of_each(ranges: list[tuple[int, int]]) -> list[int]:
    """The index, among the drawn segments in order, of each range's first."""
    out, at = [], 0
    for a, b in ranges:
        out.append(at)
        at += b - a
    return out


def _png_rgba(width: int, height: int, rgba: bytes | bytearray) -> bytes:
    """An 8-bit RGBA PNG, every row unfiltered."""

    def chunk(kind: bytes, data: bytes) -> bytes:
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data) & 0xFFFFFFFF)

    stride = width * 4
    raw = b"".join(b"\x00" + bytes(rgba[r * stride : (r + 1) * stride]) for r in range(height))
    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 6, 0, 0, 0))
        + chunk(b"IDAT", zlib.compress(raw, 9))
        + chunk(b"IEND", b"")
    )


def rendered_preview(path: pathlib.Path, info: GCodeInfo, view: str = "iso") -> dict | None:
    """The print's preview drawn from its toolpath, as the payload carries
    it, or None when nothing is drawn. Never raises."""
    try:
        png = render_png(read_toolpath(path), info, view=view)
        if png is None or len(png) > MAX_PREVIEW_BYTES:
            return None
        return {"content_type": "image/png", "data_b64": base64.b64encode(png).decode("ascii"), "kind": "rendered"}
    except Exception:  # noqa: BLE001 — the preview is decoration; the print is what matters
        log.exception("drawing a preview from the toolpath failed; the print is recorded without it")
    return None


# --- flush waste estimate ----------------------------------------------------


@dataclasses.dataclass
class FlushPair:
    source: int
    target: int
    changes: int
    volume_mm3: float  # per change, after the multiplier
    grams: float


@dataclasses.dataclass
class FlushEstimate:
    pairs: list[FlushPair]
    flush_g: float
    total_g: float
    multiplier: float
    into: dict[str, bool]
    advice: list[str]

    @property
    def share(self) -> float:
        return self.flush_g / self.total_g if self.total_g else 0.0


def _floats(value: str) -> list[float]:
    out = []
    for part in split_list(value):
        try:
            out.append(float(part))
        except ValueError:
            return []
    return out


def _luminance(hex_colour: str) -> float | None:
    """Relative luminance of #RRGGBB, for telling light from dark only."""
    c = hex_colour.strip().lstrip("#")
    if len(c) < 6:
        return None
    try:
        r, g, b = (int(c[i : i + 2], 16) / 255 for i in (0, 2, 4))
    except ValueError:
        return None
    lin = [x / 12.92 if x <= 0.04045 else ((x + 0.055) / 1.055) ** 2.4 for x in (r, g, b)]
    return 0.2126 * lin[0] + 0.7152 * lin[1] + 0.0722 * lin[2]


def flush_estimate(info: GCodeInfo, changes: dict[tuple[int, int], int]) -> FlushEstimate | None:
    """Grams purged on filament changes, from the slicer's own flush volumes:
    for each ordered pair, changes × matrix volume × multiplier × the density
    of the filament flushed in. None when the file does not say enough. It is
    an estimate of what the slicer asked for; with flushing into infill,
    objects or support some of it ends up in the print instead of the chute."""
    n = len(info.filament_type)
    matrix = _floats(info.flush.get("flush_volumes_matrix", ""))
    if n < 2 or len(matrix) < n * n:
        return None
    # A multi-nozzle printer writes one n×n block per nozzle; the first block
    # is the main nozzle's, which is the honest single number to give.
    matrix = matrix[: n * n]
    multiplier = (_floats(info.flush.get("flush_multiplier", "1")) or [1.0])[0]
    density = _floats(info.flush.get("filament_density", ""))
    pairs = []
    for (i, j), count in sorted(changes.items()):
        if not (0 <= i < n and 0 <= j < n) or i == j:
            continue
        volume = matrix[i * n + j] * multiplier
        rho = density[j] if j < len(density) and density[j] > 0 else 1.24
        pairs.append(FlushPair(i, j, count, volume, count * volume * rho / 1000))
    pairs.sort(key=lambda p: p.grams, reverse=True)
    into = {k: info.flush.get(f"flush_into_{k}", "0").strip() == "1" for k in ("infill", "objects", "support")}
    est = FlushEstimate(
        pairs=pairs,
        flush_g=sum(p.grams for p in pairs),
        total_g=sum(info.filament_used_g),
        multiplier=multiplier,
        into=into,
        advice=[],
    )
    est.advice = flush_advice(est, info)
    return est


def flush_advice(est: FlushEstimate, info: GCodeInfo) -> list[str]:
    """Recommendations for the next slice, most saving first. Nothing here
    changes the G-code: the printer's own change macro does the purge with the
    lengths the slicer wrote, so a smaller purge has to come from the slicer."""
    if est.flush_g < 0.5:
        return []
    out = []
    changes = sum(p.changes for p in est.pairs)
    worst = est.pairs[0]
    out.append(
        f"{changes} filament changes purge about {est.flush_g:.1f} g. The costliest is "
        f"{_name(info, worst.source)} → {_name(info, worst.target)}: {worst.changes} × {worst.volume_mm3:.0f} mm³ "
        f"= {worst.grams:.1f} g. Fewer changes save the most: group a colour's parts on one plate or "
        "print by object, so a colour is loaded once rather than once per layer."
    )
    if not est.into["infill"]:
        out.append(
            "Flush into infill is off. Turning it on prints part of each purge as infill that is hidden "
            "anyway; it needs enough sparse infill on the changing layers, and a dark colour can show "
            "through thin light walls."
        )
    if not est.into["objects"]:
        out.append(
            "If a part on the plate can take any colour inside (a jig, a test piece), Flush into objects "
            "sends purge into it instead of the chute."
        )
    if est.multiplier > 1:
        out.append(
            f"The flush multiplier is {est.multiplier:g}. At 1 the slicer's own volumes apply; "
            f"that alone would save about {est.flush_g * (1 - 1 / est.multiplier):.1f} g here."
        )
    darker = [p for p in est.pairs if _darker(info, p.source, p.target)]
    if darker:
        trim = sum(p.grams for p in darker) * 0.3
        if trim >= 0.5:
            names = ", ".join(f"{_name(info, p.source)} → {_name(info, p.target)}" for p in darker[:3])
            out.append(
                f"Changes to a darker colour ({names}) hide the old colour easily. Lowering those matrix "
                f"entries by about 30% would save roughly {trim:.1f} g; keep changes to a lighter colour "
                "as they are, and check the first print for streaks."
            )
    return out


def _name(info: GCodeInfo, i: int) -> str:
    colour = info.filament_colour[i] if i < len(info.filament_colour) else ""
    kind = info.filament_type[i] if i < len(info.filament_type) else ""
    return f"{i + 1} ({' '.join(x for x in (kind, colour) if x)})"


def _darker(info: GCodeInfo, source: int, target: int) -> bool:
    if max(source, target) >= len(info.filament_colour):
        return False
    a, b = _luminance(info.filament_colour[source]), _luminance(info.filament_colour[target])
    return a is not None and b is not None and b < a * 0.5


def format_flush(est: FlushEstimate | None) -> str:
    if est is None:
        return "flush estimate: not enough in the file (one filament, or no flush volume matrix)"
    if not est.pairs:
        return "flush estimate: no filament changes in this print"
    head = f"flush estimate: about {est.flush_g:.1f} g goes to purging"
    if 0 < est.flush_g <= est.total_g:
        head += f", {est.share:.0%} of the slice's {est.total_g:.1f} g"
    elif est.total_g:
        head += f"; the slice reports {est.total_g:.1f} g in all"
    if any(est.into.values()):
        head += " (an upper bound: some is flushed into the print)"
    return "\n".join([head, *(f"  - {a}" for a in est.advice)])


_PLATE_RE = re.compile(r"^(?P<project>.*?)_?plate_(?P<plate>\d+)$", re.IGNORECASE)


def names_from_path(path: pathlib.Path) -> tuple[str, str]:
    """(project, plate) from the file name. Bambu Studio exports
    <project>_plate_<n>.gcode; a plain name is the project with no plate."""
    stem = path.stem
    if stem.endswith(".gcode"):  # foo.gcode.3mf-style double extension
        stem = stem[: -len(".gcode")]
    m = _PLATE_RE.match(stem)
    if m:
        return m.group("project"), f"Plate {m.group('plate')}"
    return stem, ""


def source_name(path: pathlib.Path) -> pathlib.Path:
    """The name to derive project and plate from. PrusaSlicer-lineage slicers
    (Bambu Studio, OrcaSlicer) run the post-processing script on a temp file
    and put the real output name in $SLIC3R_PP_OUTPUT_NAME; prefer it, or every
    slice would look like a new project named after a random temp file. Bambu
    Studio sets it to the temp file itself when it slices for a Bambu printer,
    so a temp-looking name there is ignored."""
    name = os.environ.get("SLIC3R_PP_OUTPUT_NAME")
    if name and not looks_temp(pathlib.Path(name)):
        return pathlib.Path(name)
    return path


# Bambu Studio's slice temp file: /tmp/bamboo_model/<day>/<hh_mm_ss#pid#n>/
# Metadata/.<pid>.<plate index>.gcode. A name like that is never a project.
_TEMP_STEM_RE = re.compile(r"^\.?\d+\.\d+$")
_BAMBU_TEMP_DIR_RE = re.compile(r"^\d+_\d+_\d+#\d+#\d+$")
_BAMBU_TEMP_GCODE_RE = re.compile(r"^\.\d+\.(?P<plate>\d+)$")
MODEL_EXTENSIONS = (".stl", ".3mf", ".step", ".stp", ".obj", ".amf")
NAME_READ_CAP = 4 * 1024  # origin.txt holds one path
CONFIG_READ_CAP = 2 * 1024 * 1024  # model_settings.config: object and plate names, no meshes
AUTOSAVE_SIZE_CAP = 512 * 1024 * 1024  # only the zip's directory and one small member are read
LABEL_SCAN_BYTES = 8 * 1024 * 1024  # object labels sit before the first layer


def _gcode_stem(path: pathlib.PurePath) -> str:
    stem = path.stem
    if stem.endswith(".gcode"):  # foo.gcode.3mf-style double extension
        stem = stem[: -len(".gcode")]
    return stem


def looks_temp(path: pathlib.PurePath) -> bool:
    """A slicer temp file's name (.12494.0, any dot file), never a project's."""
    stem = _gcode_stem(path)
    return not stem or stem.startswith(".") or bool(_TEMP_STEM_RE.match(stem))


def strip_model_extension(name: str) -> str:
    """cutlery.stl -> cutlery: the name without the model file's extension."""
    name = name.strip()
    for ext in MODEL_EXTENSIONS:
        if name.lower().endswith(ext) and len(name) > len(ext):
            return name[: -len(ext)].strip()
    return name


def _read_capped(path: pathlib.Path, inside: pathlib.Path, cap: int) -> bytes | None:
    """At most cap bytes of a regular file directly in `inside`, never through
    a symlink; None when it is missing, has vanished, or cannot be read."""
    try:
        if path.is_symlink() or not path.is_file() or path.resolve().parent != inside:
            return None
        with path.open("rb") as f:
            return f.read(cap)
    except OSError:
        return None


def _bambu_temp_names(path: pathlib.Path) -> tuple[str, str] | None:
    """(project, plate) from Bambu Studio's temp project folder, which holds
    the G-code in Metadata/. origin.txt names the project file it was opened
    from (there is none for a project never saved, such as an imported STL);
    the autosave .3mf in the folder has the object and plate names in
    Metadata/model_settings.config. Only names are read, never the models.
    None when the path is not that layout; project "" when nothing names it."""
    m = _BAMBU_TEMP_GCODE_RE.match(_gcode_stem(path))
    folder = path.parent.parent
    if not m or path.parent.name != "Metadata" or not _BAMBU_TEMP_DIR_RE.match(folder.name):
        return None
    try:
        folder = folder.resolve(strict=True)
    except OSError:
        return None
    index = int(m.group("plate"))  # 0-based; the slicer counts plates from 1
    project = ""
    origin = _read_capped(folder / "origin.txt", folder, NAME_READ_CAP)
    if origin:
        lines = origin.decode("utf-8", "replace").strip().splitlines()
        if lines:
            named = pathlib.PureWindowsPath(lines[0].strip())  # takes / and \ alike
            if not looks_temp(named):
                project = strip_model_extension(named.name)
    plate_name, objects = _autosave_names(folder, index + 1)
    if not project and objects:
        project = strip_model_extension(objects[0])
    if not project:
        log.debug("no project name in Bambu Studio's temp folder %s", folder)
    return project, plate_name or f"Plate {index + 1}"


def _autosave_names(folder: pathlib.Path, plate_id: int) -> tuple[str, list[str]]:
    """(plate name, object names on that plate) from the autosave .3mf in the
    folder; ("", []) when there is none or it cannot be read."""
    try:  # endswith: the autosave of a project never saved is named just ".3mf"
        candidates = sorted(p for p in folder.iterdir() if p.name.lower().endswith(".3mf"))
    except OSError:
        return "", []
    for candidate in candidates:
        try:
            if candidate.is_symlink() or not candidate.is_file() or candidate.stat().st_size > AUTOSAVE_SIZE_CAP:
                continue
            with zipfile.ZipFile(candidate) as z:
                info = z.getinfo("Metadata/model_settings.config")
                if info.file_size > CONFIG_READ_CAP:
                    continue
                with z.open(info) as f:
                    xml = f.read(CONFIG_READ_CAP)
            return _model_settings_names(xml, plate_id)
        except Exception as exc:  # noqa: BLE001 — a name is never worth failing a slice
            log.debug("could not read names from %s: %s", candidate, exc)
    return "", []


def _model_settings_names(xml: bytes, plate_id: int) -> tuple[str, list[str]]:
    """(plate name, object names) from Bambu Studio's model_settings.config:
    the objects placed on plate `plate_id`, or every object when the plate
    lists none. A file with a DTD is refused: the slicer writes none, and
    entities are the only way small XML expands into a lot."""
    if b"<!DOCTYPE" in xml or b"<!ENTITY" in xml:
        raise ValueError("model_settings.config has a DTD")
    root = ElementTree.fromstring(xml)

    def meta(el: ElementTree.Element, key: str) -> str:
        for m in el.findall("metadata"):
            if m.get("key") == key:
                return (m.get("value") or "").strip()
        return ""

    objects = {o.get("id", ""): meta(o, "name") for o in root.findall("object")}
    plate_name, on_plate = "", []
    for p in root.findall("plate"):
        if meta(p, "plater_id") == str(plate_id):
            plate_name = meta(p, "plater_name")
            on_plate = [objects.get(meta(i, "object_id"), "") for i in p.findall("model_instance")]
    names = [n for n in on_plate if n] or [n for n in objects.values() if n]
    return plate_name, list(dict.fromkeys(names))


# OrcaSlicer names objects in the G-code (Bambu Studio writes only ids):
# "; printing object Benchy.stl id:0 copy 0", and for Klipper
# "EXCLUDE_OBJECT_DEFINE NAME=Benchy.stl_id_0_copy_0 ...".
_OBJECT_LABEL_RES = (
    re.compile(rb"^EXCLUDE_OBJECT_DEFINE NAME=(?P<name>\S+?)(?:_id_\d+_copy_\d+)?(?:\s|$)"),
    re.compile(rb"^; printing object (?P<name>.+?)(?: id:\d+ copy \d+)?\s*$"),
)


def gcode_object_name(path: pathlib.Path) -> str:
    """The first object the G-code names in its first LABEL_SCAN_BYTES, or ""."""
    try:
        with path.open("rb") as f:
            read = 0
            while read < LABEL_SCAN_BYTES:
                line = f.readline(64 * 1024)
                if not line:
                    break
                read += len(line)
                for rx in _OBJECT_LABEL_RES:
                    if m := rx.match(line):
                        return m.group("name").decode("utf-8", "replace").strip()
    except OSError as exc:
        log.debug("could not scan %s for object labels: %s", path, exc)
    return ""


def slice_names(path: pathlib.Path) -> tuple[str, str]:
    """(project, plate) for a slice, from the first source that names it:
    $SLIC3R_PP_OUTPUT_NAME unless it is a temp name; Bambu Studio's temp
    project folder; an object label in the G-code; the file name unless it
    is a temp name. A temp name is never sent: the project is "" then, and
    the website shows "Untitled slice". A model extension (.stl, .3mf, ...)
    is cut, as the bridge's job names are matched without it."""
    try:
        return _slice_names(path)
    except Exception as exc:  # noqa: BLE001 — a name is never worth failing a slice
        log.debug("naming the slice failed (%s); sending no project name", exc)
        return "", ""


def _slice_names(path: pathlib.Path) -> tuple[str, str]:
    source = source_name(path)
    if source is not path:
        project, plate = names_from_path(source)
        return strip_model_extension(project), plate
    found = _bambu_temp_names(path)
    if found and found[0]:
        return found
    plate = found[1] if found else ""
    if label := strip_model_extension(gcode_object_name(path)):
        return label, plate
    if looks_temp(path):
        return "", plate
    project, from_name = names_from_path(path)
    return strip_model_extension(project), from_name or plate


_COLOUR_RE = re.compile(r"#[0-9a-fA-F]{6}(?:[0-9a-fA-F]{2})?\Z")


def normalise_colour(value: str) -> str:
    """Upper-case a hex colour and clip the alpha byte the slicers append:
    #RRGGBBAA -> #RRGGBB. A value that is not a 6- or 8-digit hex colour is
    left exactly as the slicer wrote it; the server validates it as hexcolor."""
    v = value.strip()
    if _COLOUR_RE.match(v):
        return v[:7].upper()
    return v


def _at(values: list[str], i: int) -> str:
    return values[i] if i < len(values) else ""


def _grams_per_mm(info: GCodeInfo, slot: int) -> float | None:
    """Grams in one millimetre of this filament: cross-section x density. None
    when the file does not give both for the slot."""
    diameter = _floats(info.flush.get("filament_diameter", ""))
    density = _floats(info.flush.get("filament_density", ""))
    if slot >= len(diameter) or slot >= len(density) or diameter[slot] <= 0 or density[slot] <= 0:
        return None
    return math.pi * (diameter[slot] / 2) ** 2 * density[slot] / 1000


def consumptions(
    info: GCodeInfo,
    raw: dict[int, list[float]] | None = None,
    loads: dict[int, list[int]] | None = None,
) -> list[dict]:
    """One entry per filament with non-zero usage. The index in the usage
    list is the slicer's filament index, which is the AMS slot the mapping
    was made against. With `raw` and `loads` (from scan_toolpath) each entry
    also carries `layer_g`, the cumulative grams at the end of each layer,
    with the purge placed where the filament was loaded (see layer_profile);
    every filament's profile has the same length, so the layers line up across
    slots."""
    raw = raw or {}
    loads = loads or {}
    layers = max((len(per) for per in raw.values()), default=0)
    out = []
    for i, grams in enumerate(info.filament_used_g):
        if grams <= 0:
            continue
        entry = {
            "slot": i,
            "estimated_g": grams,
            "filament": {
                "vendor": _at(info.filament_vendor, i),
                "name": _at(info.filament_name, i),
                "type": _at(info.filament_type, i),
                "colour_hex": normalise_colour(_at(info.filament_colour, i)),
            },
        }
        per = raw.get(i, [])
        padded = per + [0.0] * (layers - len(per))
        if profile := layer_profile(padded, grams, _grams_per_mm(info, i), loads.get(i, ())):
            entry["layer_g"] = profile
        out.append(entry)
    return out


def payload(path: pathlib.Path) -> dict:
    return payload_and_flush(path)[0]


def payload_and_flush(path: pathlib.Path) -> tuple[dict, FlushEstimate | None]:
    info = parse_gcode(path)
    digest, changes, raw, loads = scan_toolpath(path)
    project, plate = slice_names(path)
    body = {
        "source": "script",
        "gcode_hash": digest,
        "project_name": project,
        "plate_name": plate,
        "engine": info.engine,
        "slicer_version": info.slicer_version,
        "printer_model": info.printer_model,
        "consumptions": consumptions(info, raw, loads),
    }
    if info.nozzle_diameter_mm:
        body["nozzle_diameter_mm"] = info.nozzle_diameter_mm
    try:
        flush = flush_estimate(info, changes)
    except Exception:  # noqa: BLE001 — advice must never stop the print from being recorded
        log.exception("flush estimate failed; the print is recorded without it")
        flush = None
    body.update(flush_fields(flush))
    thumb = preview(path) or rendered_preview(path, info)
    if thumb is not None:
        body["preview"] = thumb
    return body, flush


def flush_fields(est: FlushEstimate | None) -> dict:
    """The purge estimate as the print payload carries it: grams and the
    number of filament changes, only when the print changes filament at all.
    The server shows it on the print and never debits it: as far as is known
    (unverified) Bambu Studio and OrcaSlicer already count the purge in each
    filament's used grams, which the consumptions carry."""
    if est is None or not est.pairs:
        return {}
    return {
        "flush_g": round(est.flush_g, 2),
        "flush_changes": sum(p.changes for p in est.pairs),
    }


# --- config and HTTP ---------------------------------------------------------


def config_path() -> pathlib.Path:
    if os.environ.get("LAYERDECK_CONFIG"):
        return pathlib.Path(os.environ["LAYERDECK_CONFIG"])
    base = os.environ.get("XDG_CONFIG_HOME") or pathlib.Path.home() / ".config"
    return pathlib.Path(base) / "layerdeck" / "config.json"


def load_config() -> dict:
    try:
        return json.loads(config_path().read_text())
    except FileNotFoundError:
        return {}
    except (OSError, ValueError) as exc:
        log.warning("config %s is unreadable (%s); starting fresh", config_path(), exc)
        return {}


def save_config(cfg: dict) -> None:
    # The config holds the API token, the claim secret and printer access
    # codes. Write a fresh temp file created 0600 with O_EXCL (mkstemp), in
    # the same private directory, and swap it into place atomically: never a
    # predictable name a planted symlink or a looser file could stand in for,
    # never briefly world-readable, never truncated by a crash mid-write.
    path = config_path()
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    data = json.dumps(cfg, indent=2)
    fd, tmp = tempfile.mkstemp(prefix=path.name + ".", suffix=".tmp", dir=path.parent)
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w") as f:
            f.write(data)
        os.replace(tmp, path)
    except OSError:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


class HTTPError(Exception):
    def __init__(self, status: int, body: dict, headers=None):
        super().__init__(f"HTTP {status}")
        self.status, self.body = status, body
        self.headers = headers or {}


class InsecureServer(ValueError):
    """The token would travel in clear text to a remote host."""


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    # A redirect would replay the bearer token to wherever it points. The
    # server never redirects an API call, so treat one as an error.
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


_opener = urllib.request.build_opener(_NoRedirect)

_LOCAL_HOSTS = {"localhost", "127.0.0.1", "::1"}


def check_server(server: str) -> None:
    """Refuse to send a token anywhere but https, or plain http on this
    machine (local development)."""
    parts = urllib.parse.urlsplit(server)
    if parts.scheme == "https" or (parts.scheme == "http" and parts.hostname in _LOCAL_HOSTS):
        return
    raise InsecureServer(f"refusing to send the token to {server}: use https")


def request(
    method: str,
    server: str,
    path: str,
    body: dict | None = None,
    token: str | None = None,
    timeout: float = HTTP_TIMEOUT,
) -> tuple[int, dict]:
    if token:
        check_server(server)
    data = encode_body(body) if body is not None else None
    req = urllib.request.Request(server.rstrip("/") + path, data=data, method=method)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    req.add_header("User-Agent", "layerdeck-print/0.1")
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    try:
        with _opener.open(req, timeout=timeout) as resp:
            return resp.status, _json_or_empty(resp.read())
    except urllib.error.HTTPError as exc:
        raise HTTPError(exc.code, _json_or_empty(exc.read()), dict(exc.headers or {})) from exc


def encode_body(body: dict) -> bytes:
    """Compact JSON: no spaces after separators."""
    return json.dumps(body, separators=(",", ":")).encode()


def fit_body(body: dict) -> dict:
    """The body as sent. Over MAX_BODY_BYTES the preview is dropped first
    (logged); when it is still over, every consumption's layer_g goes too
    (logged) and the rest is sent. A failed print is then charged by the
    printer's progress instead."""
    size = len(encode_body(body))
    if size <= MAX_BODY_BYTES:
        return body
    slim = dict(body)
    if slim.pop("preview", None) is not None:
        log.warning("the print is %d bytes with its preview, over %d: sending it without", size, MAX_BODY_BYTES)
        size = len(encode_body(slim))
        if size <= MAX_BODY_BYTES:
            return slim
    slim["consumptions"] = [{k: v for k, v in c.items() if k != "layer_g"} for c in body.get("consumptions", [])]
    log.warning(
        "the print is %d bytes with its layer profiles, over %d: sending it without layer_g",
        size,
        MAX_BODY_BYTES,
    )
    return slim


def post(server: str, path: str, body: dict, token: str | None = None) -> tuple[int, dict]:
    return request("POST", server, path, body, token)


def _json_or_empty(raw: bytes) -> dict:
    try:
        return json.loads(raw) if raw else {}
    except ValueError:
        return {}


# --- where this script lives --------------------------------------------------

BUNDLE_NAME = "layerdeck.pyz"


def bundle_path() -> pathlib.Path | None:
    """The layerdeck.pyz this module runs from, or None when it runs as a
    plain file. Inside a zip app __file__ is a path within the archive."""
    here = pathlib.Path(__file__).resolve().parent
    return here if here.is_file() else None


def install_dir() -> pathlib.Path:
    """The folder the script was installed in: next to the .py, or next to
    the .pyz. The log goes here."""
    bundle = bundle_path()
    return bundle.parent if bundle else pathlib.Path(__file__).resolve().parent


def script_name(plain: str) -> str:
    """How the script names itself to the server and in version checks: the
    bundle's name when it runs from one, its own file name otherwise."""
    return BUNDLE_NAME if bundle_path() else plain


# How the plain files spell each of the bundle's subcommands: the file, and
# the words that come before the arguments.
_PLAIN_COMMANDS = {
    "print": ("layerdeck_print.py", ()),
    "link": ("layerdeck_print.py", ("--link",)),
    "listen": ("layerdeck_print.py", ("--listen",)),
    "verify": ("layerdeck_print.py", ("--verify",)),
    "ams": ("layerdeck_ams.py", ()),
    "service": ("layerdeck_ams.py", ("service",)),
    "outbox": ("layerdeck_print.py", ("outbox",)),
}


def command_for(*words: str, program: pathlib.Path | None = None, python: str = "python3") -> str:
    """The command a person types to run a subcommand (the first word) with
    its arguments, the way this program was started: `python3
    /home/me/layerdeck/layerdeck.pyz link` from the bundle, `python3
    /home/me/layerdeck/layerdeck_print.py --link` from the plain files,
    always with the full path of a file that exists. No words: the slicer
    hook. Every "run …" hint the scripts print comes from here. `program`
    names another bundle (the installer names the copy it put in place,
    not itself)."""
    bundle = program or bundle_path()
    subcommand, args = (words[0], words[1:]) if words else ("print", ())
    if bundle is not None:
        argv = [python, str(bundle), *words]
    elif subcommand in _PLAIN_COMMANDS:
        file, spelled = _PLAIN_COMMANDS[subcommand]
        argv = [python, str(install_dir() / file), *spelled, *args]
    else:  # update, install: only the bundle has them
        argv = [python, str(install_dir() / BUNDLE_NAME), *words]
    return subprocess.list2cmdline(argv) if sys.platform == "win32" else shlex.join(argv)


# The plain files' usage lines in the bundle's words, for --help from inside it.
_BUNDLE_SPELLING = (
    (r"\blayerdeck_print\.py --(link|listen|verify)\b", BUNDLE_NAME + r" \1"),
    (r"\blayerdeck_print\.py outbox\b", BUNDLE_NAME + " outbox"),
    (r"\blayerdeck_print\.py ", BUNDLE_NAME + " print "),
    (r"\blayerdeck_ams\.py service\b", BUNDLE_NAME + " service"),
    (r"\blayerdeck_ams\.py(?=[ \n])", BUNDLE_NAME + " ams"),
)


def usage_text(doc: str) -> str:
    """A script's docstring as its --help shows it: run from the bundle, the
    examples name the bundle's commands, not files that are not there."""
    if bundle_path() is None:
        return doc
    for pattern, replacement in _BUNDLE_SPELLING:
        doc = re.sub(pattern, replacement, doc)
    return doc


def usage_prog(subcommand: str) -> str | None:
    """argparse's prog: `layerdeck.pyz print` inside the bundle, else the file."""
    return f"{BUNDLE_NAME} {subcommand}" if bundle_path() else None


def rejected_token_message() -> str:
    """What to say when the server answers 401 to the saved token."""
    return f"the server rejected this computer's token (revoked?); relink with: {command_for('link')}"


def not_linked_message() -> str:
    return f"this computer is not linked yet; link it with: {command_for('link')}"


# --- event stream: website tests and version checks ---------------------------

# --- how this process was started, for the scripts page ----------------------
#
# A stream tells the website how its script was started, so two scripts on one
# computer can be told apart: the command with its flags, whether it runs as
# the background service, its pid and its start time. Values that could be
# secret or private never leave the computer: a flag named like a key, code,
# password, secret, token or credential, and any address (a printer's IP).

STARTED_AT = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
LAUNCH_COMMAND_MAX = 256
REDACTED = "REDACTED"
_SECRET_FLAG = re.compile(r"key|code|pass|secret|token|auth|credential|cookie|session", re.I)
_ADDRESS_FLAG = re.compile(r"(^|-)(ip|host|address|addr)($|-)", re.I)
_ADDRESS_VALUE = re.compile(r"^\[?[0-9a-f:]*:[0-9a-f:]+\]?$|^\d{1,3}(\.\d{1,3}){3}(:\d+)?$", re.I)
# A service file sets this, so the website can say "service" (service_files).
SERVICE_ENV = "LAYERDECK_SERVICE"


def redact_args(args: list[str]) -> list[str]:
    """The arguments as the website may see them: a secret or an address
    becomes REDACTED, a path keeps only its file name, a URL loses any user
    name and password. Flags themselves are kept."""
    out: list[str] = []
    hide = ""  # the flag whose value comes next, and why it is hidden
    for arg in args:
        if hide:
            out.append(REDACTED)
            hide = ""
            continue
        if arg.startswith("--") and len(arg) > 2:
            name, eq, value = arg[2:].partition("=")
            secret = bool(_SECRET_FLAG.search(name) or _ADDRESS_FLAG.search(name))
            if eq:
                out.append(f"--{name}={REDACTED if secret else _plain_value(value)}")
            else:
                out.append(arg)
                hide = name if secret else ""
            continue
        out.append(_plain_value(arg))
    return out


def _plain_value(value: str) -> str:
    if _ADDRESS_VALUE.match(value):
        return REDACTED
    parts = urllib.parse.urlsplit(value)
    if parts.scheme in ("http", "https") and parts.netloc:
        return urllib.parse.urlunsplit((parts.scheme, parts.hostname or "", "", "", "")) + (
            f":{parts.port}" if parts.port else ""
        )
    if "/" in value or "\\" in value:
        return re.split(r"[/\\]", value.rstrip("/\\"))[-1] or REDACTED
    return value


def launch_command(argv: list[str] | None = None) -> str:
    """How this process was started, as `layerdeck.pyz ams --serial SN
    --watch`: the program's own name (as command_for names it, without the
    folder) and the redacted arguments, printable and at most
    LAUNCH_COMMAND_MAX characters."""
    argv = list(sys.argv if argv is None else argv)
    program = pathlib.Path(shlex.split(command_for(), posix=sys.platform != "win32")[1]).name
    if bundle_path() is None and argv and pathlib.Path(argv[0]).name in ("layerdeck_print.py", "layerdeck_ams.py"):
        program = pathlib.Path(argv[0]).name
    text = shlex.join([program, *redact_args(argv[1:])])
    text = re.sub(r"[^\x20-\x7e]", "?", text)
    return text if len(text) <= LAUNCH_COMMAND_MAX else text[: LAUNCH_COMMAND_MAX - 3] + "..."


def launch_runner(environ=None, stdin=None) -> str:
    """service (a Layerdeck service file started it), terminal, or
    background (no terminal: a container, nohup, a scheduled task)."""
    environ = os.environ if environ is None else environ
    stdin = sys.stdin if stdin is None else stdin
    tty = bool(stdin) and stdin.isatty()
    if environ.get(SERVICE_ENV) or environ.get("XPC_SERVICE_NAME", "").startswith("app.layerdeck."):
        return "service"
    if environ.get("INVOCATION_ID") and not tty:  # a systemd unit written before 1.6.6
        return "service"
    return "terminal" if tty else "background"


def launch_info() -> dict:
    """What a stream sends about this process (docs/contracts/bridge-events.md)."""
    return {"command": launch_command(), "runner": launch_runner(), "pid": os.getpid(), "started_at": STARTED_AT}


LISTEN_SILENCE = 60  # seconds without even a ping before the stream counts as dead
LISTEN_MAX_BACKOFF = 300
_LABEL_RE = re.compile(r"[^A-Za-z0-9._ -]")


def host_label() -> str:
    """The short host name, as the website shows it (64 plain characters)."""
    return _LABEL_RE.sub("-", socket.gethostname().split(".")[0])[:64] or "unknown"


def version_tuple(version: str) -> tuple[int, ...]:
    parts = []
    for part in str(version).split("."):
        try:
            parts.append(int(part))
        except ValueError:
            break
    return tuple(parts)


def newer(latest: str, mine: str) -> bool:
    a, b = version_tuple(latest), version_tuple(mine)
    width = max(len(a), len(b))
    return a + (0,) * (width - len(a)) > b + (0,) * (width - len(b))


def check_version(versions_url: str, script: str, version: str) -> str | None:
    """The newer version the website serves for this script, or None. The
    script is never downloaded or replaced: a person decides that."""
    check_server(versions_url)  # https, or http to this machine
    req = urllib.request.Request(versions_url, headers={"User-Agent": f"{script}/{version}"})
    with _opener.open(req, timeout=HTTP_TIMEOUT) as resp:
        data = _json_or_empty(resp.read(1 << 16))
    latest = ((data.get("scripts") or {}).get(script) or {}).get("version")
    if isinstance(latest, str) and newer(latest, version):
        return latest
    return None


def iter_sse(resp, pings: bool = False):
    """(event, data) pairs from a text/event-stream response. Comments (the
    server's pings) only reset the read timeout, or come as ("ping", "") with
    pings=True. A line is capped at 64 KiB."""
    event, data = "", []
    while True:
        raw = resp.readline(1 << 16)
        if not raw:
            return
        line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
        if not line:
            if event or data:
                yield event or "message", "\n".join(data)
            event, data = "", []
        elif line.startswith(":"):
            if pings:
                yield "ping", ""
        elif line.startswith("event:"):
            event = line[6:].strip()
        elif line.startswith("data:"):
            data.append(line[5:].lstrip())


def listen_events(script: str, version: str, stop=None, on_test=None) -> None:
    """Hold the account's event stream open until stop is set: answer the
    website's Test button, and say once when a newer version is out. Runs in
    the foreground for `listen`, in a thread for `ams --watch`. Never raises:
    a dead network means retry. A missing or rejected token is said once (a
    service's log is read by people) and retried every LISTEN_MAX_BACKOFF
    seconds with the config read afresh, so relinking needs no restart and a
    service never exits into a restart loop."""
    stop = stop or threading.Event()
    threading.Thread(target=update_loop, args=(stop,), name="layerdeck-update", daemon=True).start()
    wake_outbox = start_outbox_loop(stop)
    backoff, announced, said = 5.0, None, ""
    while not stop.is_set():
        cfg = load_config()  # fresh each time: the token may have been relinked
        token, server = cfg.get("token"), cfg.get("server", DEFAULT_SERVER)
        try:
            if not token:
                raise PermissionError(not_linked_message())
            check_server(server)
            waiting = outbox_count()  # what the scripts page shows as waiting to send
            saved = {"outbox": waiting} if waiting else {}
            query = urllib.parse.urlencode(
                {"script": script, "version": version, "host": host_label(), **launch_info(), **saved}
            )
            req = urllib.request.Request(f"{server.rstrip('/')}/v1/bridge/events?{query}")
            req.add_header("Authorization", f"Bearer {token}")
            req.add_header("Accept", "text/event-stream")
            req.add_header("User-Agent", f"{script}/{version}")
            with _opener.open(req, timeout=LISTEN_SILENCE) as resp:
                client_id = ""
                for event, data in iter_sse(resp, pings=True):
                    if stop.is_set():
                        return
                    if outbox_count() != waiting:
                        # The scripts page shows what waits to send as of the
                        # connect: reconnect to say the new count.
                        log.info("saved items changed; reconnecting the event stream to say so")
                        break
                    payload = _json_or_empty(data.encode())
                    if event == "hello":
                        backoff = 5.0
                        wake_outbox.set()  # connected again: send what was saved meanwhile
                        client_id = str(payload.get("client_id", ""))
                        log.info("listening for website tests as %s on %s", script, host_label())
                        announced = _announce_update(payload, script, version, announced)
                    elif event == "test" and payload.get("test_id"):
                        _reply_to_test(server, token, str(payload["test_id"]), client_id, script, version)
                        if on_test:
                            on_test()
        except urllib.error.HTTPError as exc:
            if exc.code == 401:
                said = _say_once(f"{rejected_token_message()} (trying again every few minutes)", said)
                backoff = LISTEN_MAX_BACKOFF
        except (PermissionError, InsecureServer) as exc:
            said = _say_once(str(exc), said)
            backoff = LISTEN_MAX_BACKOFF
        except (urllib.error.URLError, OSError, ValueError) as exc:
            log.info("event stream lost (%s); reconnecting in %.0f s", exc, backoff)
        stop.wait(backoff)
        backoff = min(backoff * 2, LISTEN_MAX_BACKOFF)


def _say_once(message: str, said: str) -> str:
    """Print message unless it is the one said last; return what was said."""
    if message != said:
        print(message, file=sys.stderr)
        log.warning("%s", message)
    return message


def _announce_update(hello: dict, script: str, version: str, announced: str | None) -> str | None:
    url = hello.get("versions_url")
    if not isinstance(url, str) or not url:
        return announced
    try:
        latest = check_version(url, script, version)
    except (urllib.error.URLError, OSError, ValueError) as exc:
        log.info("could not check for a newer version: %s", exc)
        return announced
    if latest and latest != announced:
        where = hello.get("downloads_url") or url
        print(f"{script} {latest} is available (you have {version}): {where}", file=sys.stderr)
        print(f"  check the download before you use it: {verify_hint(hello.get('web_url'))}", file=sys.stderr)
        log.warning("%s %s is available (running %s): %s", script, latest, version, where)
        return latest
    return announced


def _reply_to_test(server: str, token: str, test_id: str, client_id: str, script: str, version: str) -> None:
    try:
        post(
            server,
            f"/v1/bridge/tests/{urllib.parse.quote(test_id, safe='')}/reply",
            {"client_id": client_id, "script": script, "version": version, "host": host_label()},
            token,
        )
        log.info("answered website test %s", test_id)
    except (HTTPError, urllib.error.URLError, OSError) as exc:
        log.info("could not answer test %s: %s", test_id, exc)


def terminal_title(title: str, stream) -> str:
    """Use the terminal's colours for headings and honour NO_COLOR."""
    if stream.isatty() and os.environ.get("TERM") not in (None, "", "dumb") and not os.environ.get("NO_COLOR"):
        return f"\033[1;36m{title}\033[0m"
    return title


def terminal_section(title: str, stream) -> None:
    if stream.isatty():
        print(f"\n{terminal_title(title, stream)}", file=stream)


# --- linking -----------------------------------------------------------------


def start_link(cfg: dict, announce: bool) -> dict:
    """Begin a browser handoff: ask the server for a code, open the approval
    page, save the pending link, and return without waiting. `announce` (the
    --link path, or any run with no usable browser) also prints the page and
    the code, to open on any device signed in to the site."""
    server = cfg.get("server", DEFAULT_SERVER)
    _, started = post(server, "/v1/link/start", {})
    pending = {"code": started["code"], "claim_secret": started["claim_secret"]}
    cfg["pending_link"] = pending
    url = started["verify_url"]
    remember_site(cfg, url)  # where --verify fetches signature.json
    save_config(cfg)
    log.info("approve this machine in your browser: %s (code %s)", url, pending["code"])
    opened = webbrowser.open(url)
    if announce or not opened:
        if sys.stderr.isatty():
            terminal_section("Approve this computer", sys.stderr)
            print(f"  Open  {url}", file=sys.stderr)
            print(f"  Code  {pending['code']}", file=sys.stderr)
            print("  Sign in to Layerdeck and confirm that the codes match.", file=sys.stderr)
        else:
            print(f"Approve this computer: open {url}", file=sys.stderr)
            print(f"  where you are signed in, and check it shows the code {pending['code']}", file=sys.stderr)
    return pending


def claim_once(cfg: dict, pending: dict) -> str | None:
    """One claim attempt. Returns the token if the user has approved, or None
    if the link is still pending. A 404/410 (expired or spent) surfaces as an
    HTTPError so the caller can start over."""
    server = cfg.get("server", DEFAULT_SERVER)
    status, body = post(server, "/v1/link/claim", {"code": pending["code"], "claim_secret": pending["claim_secret"]})
    if status == 200 and body.get("token"):
        cfg["token"] = body["token"]
        cfg.pop("pending_link", None)
        save_config(cfg)
        log.info("linked; token saved to %s", config_path())
        return cfg["token"]
    return None  # 202: still pending


def ensure_token_nonblocking(cfg: dict) -> str | None:
    """The slicer hook never waits. If already linked, return the token. If a
    link is pending, claim it once. Otherwise start a link, open the browser,
    and return None — the next slice claims it. Exactly one claim call, never
    a poll: the slicer is blocked on this and a print must not hang on it."""
    if cfg.get("token"):
        return cfg["token"]
    pending = cfg.get("pending_link") or start_link(cfg, announce=False)
    try:
        token = claim_once(cfg, pending)
    except HTTPError as exc:
        if exc.status in (404, 410):
            log.info("link code %s expired; starting over", pending["code"])
            cfg.pop("pending_link", None)
            save_config(cfg)
            start_link(cfg, announce=False)
            return None
        raise
    if token:
        return token
    log.info("waiting for approval of code %s; will record on the next slice", pending["code"])
    return None


def link_interactive(cfg: dict, wait_seconds: int) -> str | None:
    """The explicit --link command: start a link if needed and poll for
    approval. Unlike the hook it waits. Returns the token, or None if the wait
    elapses. Polls every LINK_POLL_INTERVAL seconds, well under the server's
    per-minute claim limit; a 429 is "wait and retry", not a failure."""
    pending = cfg.get("pending_link") or start_link(cfg, announce=True)
    deadline = time.monotonic() + wait_seconds
    while True:
        try:
            token = claim_once(cfg, pending)
        except HTTPError as exc:
            if exc.status in (404, 410):
                log.info("link code %s expired; starting over", pending["code"])
                cfg.pop("pending_link", None)
                save_config(cfg)
                pending = start_link(cfg, announce=True)
                continue
            if exc.status != 429:
                raise
            token = None  # rate limited: fall through to wait and retry
        if token:
            return token
        if time.monotonic() >= deadline:
            log.info("not approved yet; run --link again after approving code %s", pending["code"])
            return None
        time.sleep(LINK_POLL_INTERVAL)


# --- outbox: what could not be sent yet ----------------------------------------
#
# A print, a print event or a plate image that could not reach the server (no
# network, the server down, the computer not linked yet or its token revoked)
# is kept on disk and sent later, in the order it was made. Each is one JSON
# file in the outbox folder next to the config (~/.config/layerdeck/outbox),
# written atomically and private (0600), named
#   <creation time, ns>-<kind>-<hash of its key>.json
# so the folder sorts in creation order and a second copy of one record (a
# re-slice of the same plate) replaces the first instead of queueing twice.
# An item names the server it was meant for and never holds the token: the
# token in the config when it is sent is the one used.
#
# Never queued: the AMS tray report (each one is the whole AMS, resent on
# every change and every few minutes, so the next one supersedes a lost one,
# and an old one delivered late would set the trays back) and live progress
# (stale by the time it could be resent).
#
# Delivery is idempotent on the server (a print by gcode_hash and plate, an
# event by printer, job and state, a preview keeps the first), so a resend
# after a crash between "sent" and "removed" records nothing twice.

OUTBOX_FORMAT = "layerdeck-outbox"
OUTBOX_MAX_ITEMS = 500
OUTBOX_MAX_BYTES = 50 << 20
OUTBOX_MAX_PREVIEW = 1 << 20  # a plate image bigger than this is not kept
OUTBOX_MAX_REJECTED = 100
OUTBOX_OLD_DAYS = 30  # older items are still sent (with their own times), with a warning
OUTBOX_PREVIEW_TRIES = 10  # a preview answered 404 (its print not bound yet) is retried this often
OUTBOX_EVERY = 300  # seconds between flushes of a background process while all is well
OUTBOX_RETRY_FIRST = 60  # seconds before the first retry after a failed flush; doubles
OUTBOX_MAX_BACKOFF = 1800
HOOK_FLUSH_BUDGET = 10.0  # seconds the slicer hook spends on older items
OUTBOX_POLL = 5.0  # seconds between looks at the config (a relink) and the wake-up
OUTBOX_LOCKED_RETRY = 15.0  # seconds before trying again when another process held the outbox

_outbox_thread_lock = threading.Lock()
_outbox_seq = [0]
_outbox_said: set[str] = set()


def outbox_dir() -> pathlib.Path:
    return config_path().parent / "outbox"


def _write_private(path: pathlib.Path, data: bytes) -> None:
    """Write data to path atomically: a 0600 temp file in the same folder,
    flushed to disk, then renamed over path."""
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix="." + path.name + ".", suffix=".tmp", dir=path.parent)
    try:
        if hasattr(os, "fchmod"):
            os.fchmod(fd, 0o600)
        with os.fdopen(fd, "wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.replace(tmp, path)
    except BaseException:
        with contextlib.suppress(OSError):
            os.unlink(tmp)
        raise
    if os.name != "nt":  # make the rename itself durable
        with contextlib.suppress(OSError):
            dfd = os.open(path.parent, os.O_RDONLY)
            try:
                os.fsync(dfd)
            finally:
                os.close(dfd)


def _key_hash(key: str) -> str:
    return hashlib.sha256(key.encode()).hexdigest()[:16]


def _now_utc() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def outbox_files(folder: pathlib.Path | None = None) -> list[pathlib.Path]:
    """The waiting items, oldest first (their names sort by creation time)."""
    folder = folder or outbox_dir()
    try:
        return sorted(p for p in folder.iterdir() if p.suffix == ".json" and not p.name.startswith("."))
    except OSError:
        return []


def _drop_stale_temps() -> None:
    """A temp file a crash left behind mid-write (the item it was for is
    either whole under its own name or was never saved)."""
    try:
        temps = [p for p in outbox_dir().iterdir() if p.name.startswith(".") and p.name.endswith(".tmp")]
    except OSError:
        return
    for p in temps:
        with contextlib.suppress(OSError):
            if time.time() - p.stat().st_mtime > 3600:
                p.unlink()


def outbox_count() -> int:
    return len(outbox_files())


def read_item(path: pathlib.Path) -> dict | None:
    try:
        item = json.loads(path.read_text())
    except (OSError, ValueError):
        return None
    return item if isinstance(item, dict) and item.get("format") == OUTBOX_FORMAT else None


def outbox_put(
    kind: str, key: str, method: str, path: str, body: dict, server: str, label: str = "", group: str = ""
) -> pathlib.Path | None:
    """Save a request to send later; returns its file, or None when the
    outbox cannot be written (the caller then sends from memory, as before).
    A second item with the same kind and key replaces the first in place. A
    plate image over OUTBOX_MAX_PREVIEW is not kept. `group` keeps items in
    order: once one of a group waits, the later ones of it wait too."""
    item = {
        "format": OUTBOX_FORMAT,
        "kind": kind,
        "key": key,
        "group": group,
        "label": label[:200],
        "method": method,
        "path": path,
        "server": server.rstrip("/"),
        "created_at": _now_utc(),
        "attempts": 0,
        "last_error": "",
        "body": body,
    }
    data = json.dumps(item, separators=(",", ":")).encode()
    if kind == "preview" and len(data) > OUTBOX_MAX_PREVIEW:
        log.info("plate image %s is %d bytes, over %d: not kept to send later", label, len(data), OUTBOX_MAX_PREVIEW)
        return None
    folder = outbox_dir()
    suffix = f"-{kind}-{_key_hash(key)}.json"
    try:
        folder.mkdir(mode=0o700, parents=True, exist_ok=True)
        same = sorted(folder.glob("*" + suffix))
        if same:
            target = same[0]
            old = read_item(target)
            if old and old.get("created_at"):
                item["created_at"] = old["created_at"]
                data = json.dumps(item, separators=(",", ":")).encode()
        else:
            with _outbox_thread_lock:
                _outbox_seq[0] = max(_outbox_seq[0] + 1, time.time_ns())
                stamp = _outbox_seq[0]
            target = folder / f"{stamp:019d}{suffix}"
        _write_private(target, data)
    except OSError as exc:
        log.warning("cannot save %s to send later in %s: %s", label or kind, folder, exc)
        return None
    _enforce_outbox_cap(folder)
    return target


def _enforce_outbox_cap(folder: pathlib.Path) -> None:
    """Past OUTBOX_MAX_ITEMS or OUTBOX_MAX_BYTES drop the oldest plate images;
    a print or a print event is never dropped, only warned about."""
    files = outbox_files(folder)
    sizes = {}
    for p in files:
        with contextlib.suppress(OSError):
            sizes[p] = p.stat().st_size
    count, total = len(sizes), sum(sizes.values())
    if count <= OUTBOX_MAX_ITEMS and total <= OUTBOX_MAX_BYTES:
        return
    for p in [p for p in sizes if "-preview-" in p.name]:
        if count <= OUTBOX_MAX_ITEMS and total <= OUTBOX_MAX_BYTES:
            break
        with contextlib.suppress(OSError):
            p.unlink()
            count, total = count - 1, total - sizes[p]
            log.warning("the outbox is full: dropped the plate image %s", p.name)
    if count > OUTBOX_MAX_ITEMS or total > OUTBOX_MAX_BYTES:
        log.warning(
            "the outbox holds %d items (%.1f MB), over its cap of %d or %d MB; prints and print events are kept",
            count,
            total / 1e6,
            OUTBOX_MAX_ITEMS,
            OUTBOX_MAX_BYTES >> 20,
        )


@contextlib.contextmanager
def outbox_lock(wait: float = 0.0):
    """Yields True for the one flusher of the outbox: the slicer hook, a
    listen service and an AMS service may all flush. Waits up to `wait`
    seconds for another to finish. Closing the file (or the process dying)
    releases it."""
    folder = outbox_dir()
    deadline = time.monotonic() + wait
    got = _outbox_thread_lock.acquire(timeout=wait) if wait > 0 else _outbox_thread_lock.acquire(blocking=False)
    if not got:
        yield False
        return
    try:
        try:
            folder.mkdir(mode=0o700, parents=True, exist_ok=True)
            f = open(folder / ".lock", "a+")
        except OSError:
            yield False
            return
        with f:
            while True:
                try:
                    if os.name == "nt":
                        import msvcrt

                        msvcrt.locking(f.fileno(), msvcrt.LK_NBLCK, 1)
                    else:
                        import fcntl

                        fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    break
                except OSError:
                    if time.monotonic() >= deadline:
                        yield False
                        return
                    time.sleep(0.1)
            yield True
    finally:
        _outbox_thread_lock.release()


@dataclasses.dataclass
class FlushResult:
    sent: list = dataclasses.field(default_factory=list)  # (item, status, response), in order
    rejected: list = dataclasses.field(default_factory=list)  # (item, status, response)
    waiting: int = 0  # items still in the outbox for this server
    other_server: int = 0  # items kept for a server this computer is not linked to now
    stopped: str = ""  # why the flush stopped early: offline, the token, the server, busy
    retry_after: float = 0.0
    locked: bool = False  # another process was flushing

    def outcome(self, path: pathlib.Path) -> str:
        """sent, rejected or waiting, for one item's file."""
        if any(i.get("_file") == path.name for i, _, _ in self.sent):
            return "sent"
        if any(i.get("_file") == path.name for i, _, _ in self.rejected):
            return "rejected"
        return "waiting"

    def response(self, path: pathlib.Path) -> tuple[int, dict]:
        for item, status, resp in self.sent + self.rejected:
            if item.get("_file") == path.name:
                return status, resp
        return 0, {}


def _reject(path: pathlib.Path, item: dict, status: int, resp: dict) -> None:
    """Move a refused item to rejected/, with the answer, for inspection."""
    folder = path.parent / "rejected"
    item = {k: v for k, v in item.items() if not k.startswith("_")}
    item["rejected"] = {"status": status, "response": resp, "at": _now_utc()}
    try:
        _write_private(folder / path.name, json.dumps(item, separators=(",", ":")).encode())
        path.unlink()
    except OSError as exc:
        log.warning("cannot move %s to %s: %s", path.name, folder, exc)
        return
    for old in outbox_files(folder)[:-OUTBOX_MAX_REJECTED]:
        with contextlib.suppress(OSError):
            old.unlink()


def _say_once_in_log(message: str, level: int = logging.WARNING) -> None:
    if message not in _outbox_said:
        _outbox_said.add(message)
        log.log(level, "%s", message)


def _short(exc: BaseException) -> str:
    reason = getattr(exc, "reason", None)
    return str(reason if reason is not None else exc)[:300]


def flush_outbox(
    wait: float = 0.0, deadline: float | None = None, must: pathlib.Path | None = None, cfg: dict | None = None
) -> FlushResult:
    """Send the waiting items in creation order with the config's token.
    Stops at the first sign that nothing more will go through (no network, a
    rejected token, a 429, two server errors in a row); 400, 404, 409, 422 and
    other refusals are permanent and move the item to rejected/. After
    `deadline` (time.monotonic) only `must` is still tried. Items for another
    server than the config's stay and are not sent."""
    result = FlushResult()
    _drop_stale_temps()
    if not outbox_files():
        return result
    with outbox_lock(wait) as mine:
        if not mine:
            result.locked = True
            result.stopped = "another Layerdeck process is sending saved items"
            result.waiting = outbox_count()
            return result
        cfg = load_config() if cfg is None else cfg
        token, server = cfg.get("token"), str(cfg.get("server", DEFAULT_SERVER)).rstrip("/")
        failures, held_groups, old = 0, set(), 0
        cutoff = time.time() - OUTBOX_OLD_DAYS * 86400
        others: set[str] = set()
        for path in outbox_files():
            item = read_item(path)
            if item is None:
                log.warning("%s is not an outbox item; moved to rejected/", path.name)
                _reject(path, {"unreadable": path.name}, 0, {})
                continue
            item["_file"] = path.name
            if item.get("server") != server:
                result.other_server += 1
                others.add(str(item.get("server")))
                continue
            group = item.get("group") or ""
            late = deadline is not None and time.monotonic() >= deadline and path != must
            if result.stopped or late or (group and group in held_groups):
                result.waiting += 1
                if group:
                    held_groups.add(group)
                continue
            if _epoch(item.get("created_at")) < cutoff:
                old += 1
            if not token:
                result.stopped = "this computer is not linked"
                result.waiting += 1
                continue
            timeout = HTTP_TIMEOUT
            if deadline is not None and path != must:
                timeout = max(1.0, min(HTTP_TIMEOUT, deadline - time.monotonic()))
            outcome, status, resp, error, retry_after = _deliver(item, server, token, timeout)
            if outcome == "sent":
                failures = 0
                with contextlib.suppress(FileNotFoundError):
                    path.unlink()
                result.sent.append((item, status, resp))
                continue
            if outcome == "rejected":
                failures = 0
                log.warning(
                    "the server refused saved %s %s (%s %s); moved to %s",
                    item.get("kind"),
                    item.get("label") or path.name,
                    status,
                    json.dumps(resp)[:300],
                    path.parent / "rejected",
                )
                _reject(path, item, status, resp)
                result.rejected.append((item, status, resp))
                continue
            # Kept: note the attempt, keep its group in order.
            item["attempts"] = int(item.get("attempts") or 0) + 1
            item["last_error"] = error
            item["last_attempt_at"] = _now_utc()
            if outcome == "retry" and item.get("kind") == "preview" and item["attempts"] >= OUTBOX_PREVIEW_TRIES:
                log.warning("saved plate image %s still has no print after %d tries; moved to rejected/",
                            item.get("label"), item["attempts"])  # fmt: skip
                _reject(path, item, status, resp)
                result.rejected.append((item, status, resp))
                continue
            with contextlib.suppress(OSError):
                _write_private(path, json.dumps({k: v for k, v in item.items() if k != "_file"},
                                                separators=(",", ":")).encode())  # fmt: skip
            result.waiting += 1
            if group:
                held_groups.add(group)
            if outcome == "server":
                failures += 1
                if failures >= 2:
                    result.stopped = f"the server is failing ({error})"
            elif outcome == "stop":
                result.stopped, result.retry_after = error, retry_after
        if old:
            _say_once_in_log(f"{old} saved items are older than {OUTBOX_OLD_DAYS} days; they are still sent, "
                             "with their own times")  # fmt: skip
        if others:
            _say_once_in_log(
                f"{result.other_server} saved items are for {', '.join(sorted(others))}, not {server} that this "
                f"computer is linked to now; they stay saved and go only to their own server. Drop them with: "
                f"{command_for('outbox', 'clear', '--other-servers')}"
            )
        backlog = [i for i, _, _ in result.sent if must is None or i.get("_file") != must.name]
        if backlog:
            log.info("sent %d saved item%s", len(backlog), "" if len(backlog) == 1 else "s")
    return result


def _epoch(stamp) -> float:
    """Seconds since 1970 of a saved "YYYY-MM-DDTHH:MM:SSZ"; now when unreadable."""
    try:
        return float(calendar.timegm(time.strptime(str(stamp), "%Y-%m-%dT%H:%M:%SZ")))
    except (TypeError, ValueError, OverflowError):
        return time.time()


def _deliver(item: dict, server: str, token: str, timeout: float) -> tuple[str, int, dict, str, float]:
    """One try: (outcome, status, response, error, retry_after). outcome:
    sent; rejected (permanent); retry (keep this one, go on with the others);
    server (a server error); stop (nothing more will go through now)."""
    try:
        status, resp = request(item["method"], server, item["path"], item.get("body"), token, timeout=timeout)
        return "sent", status, resp, "", 0.0
    except HTTPError as exc:
        status, resp = exc.status, exc.body
        if status in (401, 403):
            _say_once_in_log(f"{rejected_token_message()}; saved items wait until then")
            return "stop", status, resp, f"the token was refused ({status})", 0.0
        if status == 429:
            try:
                wait = float((exc.headers or {}).get("Retry-After") or 60)
            except (TypeError, ValueError):
                wait = 60.0
            return "stop", status, resp, "the server asked to wait (429)", wait
        if status == 408 or status >= 500:
            return "server", status, resp, f"the server answered {status}", 0.0
        if status == 404 and item.get("kind") == "preview":
            return "retry", status, resp, "the print for this job is not recorded yet (404)", 0.0
        return "rejected", status, resp, f"refused ({status})", 0.0
    except InsecureServer as exc:
        return "stop", 0, {}, str(exc), 0.0
    except (urllib.error.URLError, OSError, http.client.HTTPException) as exc:
        return "stop", 0, {}, f"could not reach the server: {_short(exc)}", 0.0


def outbox_loop(stop: threading.Event, wake: threading.Event) -> None:
    """A background process's flusher: at start, after the stream reconnects
    (wake), when the token in the config changes (a relink), every
    OUTBOX_EVERY seconds, and after a failure with a backoff from
    OUTBOX_RETRY_FIRST up to OUTBOX_MAX_BACKOFF."""
    delay, due, token = OUTBOX_RETRY_FIRST, 0.0, object()
    while not stop.is_set():
        now = time.monotonic()
        current = load_config().get("token")
        if current != token:
            token, due = current, now
        if wake.is_set():
            wake.clear()
            due = min(due, now)
        if now >= due:
            try:
                result = flush_outbox(wait=5.0)
            except Exception:  # noqa: BLE001 — the flusher must outlive any one bad item
                log.exception("sending saved items failed")
                result = FlushResult(waiting=1, stopped="error")
            if result.locked:  # another process is sending: not a failure, look again soon
                due = now + OUTBOX_LOCKED_RETRY
            elif result.stopped and result.waiting:
                due = now + max(delay, result.retry_after)
                delay = min(delay * 2, OUTBOX_MAX_BACKOFF)
                log.info("%d saved items wait (%s); next try in %.0f s", result.waiting, result.stopped,
                         due - now)  # fmt: skip
            else:
                delay, due = OUTBOX_RETRY_FIRST, now + OUTBOX_EVERY
        stop.wait(min(OUTBOX_POLL, max(0.05, due - time.monotonic())))


def start_outbox_loop(stop: threading.Event) -> threading.Event:
    """Start outbox_loop in a daemon thread; returns the event that wakes it."""
    wake = threading.Event()
    _outbox_wakes.append(wake)
    threading.Thread(target=outbox_loop, args=(stop, wake), name="layerdeck-outbox", daemon=True).start()
    return wake


_outbox_wakes: list[threading.Event] = []


def outbox_poke() -> None:
    """Ask this process's background flusher to send the outbox soon: what
    was saved could not be sent now because another flush was running."""
    for wake in _outbox_wakes:
        wake.set()


def _age(created_at: str) -> str:
    seconds = time.time() - _epoch(created_at)
    for unit, size in (("d", 86400), ("h", 3600), ("min", 60)):
        if seconds >= size:
            return f"{int(seconds // size)} {unit}"
    return f"{int(max(seconds, 0))} s"


def outbox_main(argv: list[str], out=None) -> int:
    """`outbox` (list), `outbox flush`, `outbox clear --rejected|--other-servers`."""
    out = out or sys.stdout
    parser = argparse.ArgumentParser(
        prog=usage_prog("outbox") or "layerdeck_print.py outbox",
        description="What this computer saved to send later because it could not reach the server, and why. "
        "Background services send it on their own; flush sends it now.",
    )
    sub = parser.add_subparsers(dest="action")
    sub.add_parser("list", help="list the saved items (the default)")
    sub.add_parser("flush", help="send the saved items now")
    clear = sub.add_parser("clear", help="delete saved items")
    which = clear.add_mutually_exclusive_group(required=True)
    which.add_argument("--rejected", action="store_true", help="the items the server refused, kept in rejected/")
    which.add_argument("--other-servers", action="store_true", help="items for a server this computer left")
    args = parser.parse_args(argv)
    folder = outbox_dir()
    if args.action == "clear":
        if args.rejected:
            files = outbox_files(folder / "rejected")
        else:
            server = str(load_config().get("server", DEFAULT_SERVER)).rstrip("/")
            files = [p for p in outbox_files(folder) if (read_item(p) or {}).get("server") != server]
        for p in files:
            with contextlib.suppress(OSError):
                p.unlink()
        print(f"deleted {len(files)} item{'' if len(files) == 1 else 's'}", file=out)
        return 0
    if args.action == "flush":
        result = flush_outbox(wait=30.0)
        print(f"sent {len(result.sent)}, refused {len(result.rejected)}, waiting {result.waiting}"
              + (f" ({result.stopped})" if result.stopped else ""), file=out)  # fmt: skip
        if result.other_server:
            print(f"{result.other_server} kept for another server", file=out)
        return 0 if not result.waiting else 1
    files = outbox_files(folder)
    rejected = outbox_files(folder / "rejected")
    if not files:
        print(f"nothing waiting to send ({folder})", file=out)
    else:
        print(f"{len(files)} waiting to send in {folder}", file=out)
        rows = [("KIND", "AGE", "TRIES", "WHAT", "LAST ERROR")]
        server = str(load_config().get("server", DEFAULT_SERVER)).rstrip("/")
        for p in files:
            item = read_item(p) or {}
            what = item.get("label") or p.name
            if item.get("server") != server:
                what += f" (for {item.get('server')})"
            rows.append((str(item.get("kind", "?")), _age(item.get("created_at", "")), str(item.get("attempts", 0)),
                         what, item.get("last_error") or "-"))  # fmt: skip
        widths = [max(len(r[i]) for r in rows) for i in range(4)]
        for r in rows:
            print("  ".join(c.ljust(w) for c, w in zip(r, widths)) + "  " + r[4], file=out)
    if rejected:
        print(
            f"{len(rejected)} refused by the server, kept in {folder / 'rejected'}; "
            f"delete them with: {command_for('outbox', 'clear', '--rejected')}",
            file=out,
        )
    return 0


# --- main --------------------------------------------------------------------


def write_preview(gcode: pathlib.Path, out: pathlib.Path) -> int:
    """--preview: the preview the print would carry, written to out."""
    try:
        thumb = preview(gcode) or rendered_preview(gcode, parse_gcode(gcode))
        if thumb is None:
            print(f"{gcode} has no thumbnail and no toolpath to draw", file=sys.stderr)
            return 1
        out.write_bytes(base64.b64decode(thumb["data_b64"]))
    except OSError as exc:
        print(f"cannot write the preview: {exc}", file=sys.stderr)
        return 1
    print(f"wrote the {thumb['kind']} preview ({thumb['content_type']}) to {out}", file=sys.stderr)
    return 0


def submit(cfg: dict, gcode: pathlib.Path, dry_run: bool) -> None:
    body, flush = payload_and_flush(gcode)
    # The estimate is advice for the next slice, logged here; the print carries
    # its grams for information only (flush_fields).
    for line in format_flush(flush).splitlines():
        log.info("%s", line)
    if dry_run:
        print(json.dumps(body, indent=2))
        print(format_flush(flush), file=sys.stderr)
        return
    body = fit_body(body)
    # When it was sliced: a print sent late from the outbox is dated to it, so
    # the printer's job events still find it (an API before 1.6.8 ignores it).
    body["sliced_at"] = _now_utc()
    label = " ".join(x for x in (body["project_name"], body["plate_name"]) if x) or body["gcode_hash"][:12]
    server = str(cfg.get("server", DEFAULT_SERVER))
    # Saved before anything is sent, so a slice made offline, before the link
    # is approved, or with a revoked token is sent later (outbox_put).
    saved = outbox_put(
        "print", f"{body['gcode_hash']}\n{body['plate_name']}", "POST", "/v1/prints", body, server, label=label
    )
    if saved is None:  # the outbox cannot be written: send it once from memory
        token = ensure_token_nonblocking(cfg)
        if token:
            _log_print_answer(*post(server, "/v1/prints", body, token), label)
        return
    try:
        token = ensure_token_nonblocking(cfg)
    except (HTTPError, urllib.error.URLError, OSError, InsecureServer) as exc:
        log.info("saved print %s to send later (could not reach the server: %s)", label, _short(exc))
        return
    if not token:  # link pending: sent after approval, by the next slice or a background service
        log.info("saved print %s to send later (this computer is not linked yet)", label)
        return
    result = flush_outbox(wait=HOOK_FLUSH_BUDGET, deadline=time.monotonic() + HOOK_FLUSH_BUDGET, must=saved)
    outcome = result.outcome(saved)
    if outcome == "sent":
        _log_print_answer(*result.response(saved), label)
    elif outcome == "waiting":
        log.warning("saved print %s to send later (%s)", label, result.stopped or "not sent yet")
        if result.stopped.startswith("the token was refused"):
            log.warning("%s", rejected_token_message())


def _log_print_answer(status: int, resp: dict, label: str) -> None:
    if status == 201:
        log.info("recorded print %s (%s)", resp.get("id"), label)
    elif status == 200:
        log.info("print already recorded as %s", resp.get("id"))
    else:
        log.warning("unexpected status %s: %s", status, resp)


# --- signed downloads: --verify ----------------------------------------------
#
# The site serves /downloads/signature.json: a manifest naming every file of
# one release with its SHA-256, and an Ed25519 signature over the manifest's
# exact bytes, made in CI with a key only CI holds. --verify checks the
# signature with SIGNING_PUBLIC_KEY, then each file's hash. It reads the files
# and never runs, imports or installs any of them.
#
# Ed25519 verification (RFC 8032, section 5.1.7), because the standard library
# has none. Only verification: nothing here holds or makes a private key.

_P = 2**255 - 19
_L = 2**252 + 27742317777372353535851937790883648493
_D = -121665 * pow(121666, _P - 2, _P) % _P
_SQRT_M1 = pow(2, (_P - 1) // 4, _P)


def _ed_add(a: tuple, b: tuple) -> tuple:
    # Extended twisted Edwards coordinates (X, Y, Z, T), x = X/Z, y = Y/Z.
    x1, y1, z1, t1 = a
    x2, y2, z2, t2 = b
    pa = (y1 - x1) * (y2 - x2) % _P
    pb = (y1 + x1) * (y2 + x2) % _P
    pc = 2 * t1 * t2 * _D % _P
    pd = 2 * z1 * z2 % _P
    e, f, g, h = pb - pa, pd - pc, pd + pc, pb + pa
    return (e * f % _P, g * h % _P, f * g % _P, e * h % _P)


def _ed_mul(s: int, point: tuple) -> tuple:
    out = (0, 1, 1, 0)
    while s:
        if s & 1:
            out = _ed_add(out, point)
        point = _ed_add(point, point)
        s >>= 1
    return out


def _ed_equal(a: tuple, b: tuple) -> bool:
    return (a[0] * b[2] - b[0] * a[2]) % _P == 0 and (a[1] * b[2] - b[1] * a[2]) % _P == 0


def _ed_decode(data: bytes) -> tuple | None:
    if len(data) != 32:
        return None
    y = int.from_bytes(data, "little")
    sign, y = y >> 255, y & ((1 << 255) - 1)
    if y >= _P:
        return None
    x2 = (y * y - 1) * pow(_D * y * y + 1, _P - 2, _P) % _P
    x = pow(x2, (_P + 3) // 8, _P)
    if (x * x - x2) % _P:
        x = x * _SQRT_M1 % _P
    if (x * x - x2) % _P or (x == 0 and sign):
        return None
    if x & 1 != sign:
        x = _P - x
    return (x, y, 1, x * y % _P)


_ED_BASE = _ed_decode((4 * pow(5, _P - 2, _P) % _P).to_bytes(32, "little"))


def ed25519_verify(public_key: bytes, message: bytes, signature: bytes) -> bool:
    """True when signature is public_key's Ed25519 signature of message."""
    if len(signature) != 64:
        return False
    a, r = _ed_decode(public_key), _ed_decode(signature[:32])
    s = int.from_bytes(signature[32:], "little")
    if a is None or r is None or s >= _L:
        return False
    k = int.from_bytes(hashlib.sha512(signature[:32] + public_key + message).digest(), "little") % _L
    return _ed_equal(_ed_mul(s, _ED_BASE), _ed_add(r, _ed_mul(k, a)))


class VerifyError(Exception):
    """signature.json cannot be trusted; the message says why."""


# Where each member of layerdeck.pyz comes from, as the manifest names it.
PYZ_MEMBERS = {
    "__main__.py": "layerdeck_main.py",
    "layerdeck_print.py": "layerdeck_print.py",
    "layerdeck_ams.py": "layerdeck_ams.py",
}


def remember_site(cfg: dict, url: str) -> None:
    """Keep the website's origin (from a link's verify_url) for --verify."""
    parts = urllib.parse.urlsplit(str(url or ""))
    if parts.scheme in ("http", "https") and parts.netloc:
        cfg["site"] = f"{parts.scheme}://{parts.netloc}"


def verify_hint(site: str | None = None) -> str:
    """The command that checks a downloaded file with this installed copy."""
    return command_for("verify", "DOWNLOADED_FILE", *(["--site", site] if site else []))


def check_signature(doc: dict, public_key: str) -> dict:
    """The manifest signature.json signs, once its signature is checked with
    public_key (base64). Raises VerifyError otherwise."""
    if not public_key:
        raise VerifyError(
            "this copy has no signing key pinned (SIGNING_PUBLIC_KEY is empty), so it cannot check a signature"
        )
    if doc.get("signed") is not True:
        raise VerifyError("the site serves an unsigned build: there is no signature to check")
    manifest = doc.get("manifest")
    if not isinstance(manifest, str):
        raise VerifyError("signature.json has no manifest")
    if doc.get("public_key") and doc["public_key"] != public_key:
        raise VerifyError(
            f"the release is signed with key {doc['public_key']}, not the one this copy trusts ({public_key})"
        )
    try:
        key = base64.b64decode(public_key, validate=True)
        signature = base64.b64decode(str(doc.get("signature", "")), validate=True)
    except ValueError as exc:
        raise VerifyError(f"the key or the signature is not valid base64 ({exc})") from exc
    if not ed25519_verify(key, manifest.encode(), signature):
        raise VerifyError(
            "the signature does not match the manifest: the release was altered or signed with another key"
        )
    return parse_manifest(manifest)


def parse_manifest(manifest: str) -> dict:
    try:
        parsed = json.loads(manifest)
    except ValueError as exc:
        raise VerifyError(f"the manifest is not JSON ({exc})") from exc
    files = parsed.get("files") if isinstance(parsed, dict) else None
    if not isinstance(files, dict) or not all(isinstance(v, str) for v in files.values()):
        raise VerifyError("the manifest lists no files")
    return {"version": str(parsed.get("version", "")), "files": files}


def fetch_signature(site: str) -> dict:
    url = site.rstrip("/") + "/downloads/signature.json"
    check_server(url)  # https, or http to this machine
    req = urllib.request.Request(url, headers={"User-Agent": f"layerdeck_print.py/{VERSION}"})
    # Redirects are fine here: what comes back is checked against the pinned
    # key, and no token is sent.
    with urllib.request.urlopen(req, timeout=HTTP_TIMEOUT) as resp:
        doc = _json_or_empty(resp.read(1 << 20))
    if not doc:
        raise VerifyError(f"{url} did not answer with signature.json")
    return doc


def site_from_hello(cfg: dict) -> str | None:
    """The website's origin as the API's event stream names it on connect."""
    token, server = cfg.get("token"), cfg.get("server", DEFAULT_SERVER)
    if not token:
        return None
    check_server(server)
    query = urllib.parse.urlencode(
        {"script": script_name("layerdeck_print.py"), "version": VERSION, "host": host_label()}
    )
    req = urllib.request.Request(f"{server.rstrip('/')}/v1/bridge/events?{query}")
    req.add_header("Authorization", f"Bearer {token}")
    req.add_header("Accept", "text/event-stream")
    with _opener.open(req, timeout=HTTP_TIMEOUT) as resp:
        for event, data in iter_sse(resp):
            if event == "hello":
                site = _json_or_empty(data.encode()).get("web_url")
                return site if isinstance(site, str) and site else None
    return None


def _sha256_file(path: pathlib.Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as f:
        for block in iter(lambda: f.read(1 << 16), b""):
            digest.update(block)
    return digest.hexdigest()


def check_file(path: pathlib.Path, files: dict) -> list[str]:
    """What is wrong with one downloaded file against the manifest; empty
    when it is a file the release lists. A renamed download is still found
    by its hash."""
    if not path.is_file():
        return [f"{path}: no such file"]
    digest = _sha256_file(path)
    named = [name for name, want in files.items() if want == digest]
    problems = []
    if not named:
        want = files.get(path.name)
        detail = f"its SHA-256 is {digest}" + (f", the release's {path.name} is {want}" if want else "")
        problems.append(f"{path}: not a file this release lists ({detail})")
    if path.suffix == ".pyz" or BUNDLE_NAME in named:
        problems += _check_pyz_members(path, files)
    return problems


def _check_pyz_members(path: pathlib.Path, files: dict) -> list[str]:
    try:
        with zipfile.ZipFile(path) as zf:
            names = zf.namelist()
            problems = [f"{path}: holds {n}, which the release does not" for n in names if n not in PYZ_MEMBERS]
            for member, source in PYZ_MEMBERS.items():
                if member not in names:
                    problems.append(f"{path}: {member} is missing")
                elif hashlib.sha256(zf.read(member)).hexdigest() != files.get(source):
                    problems.append(f"{path}: {member} differs from the signed {source}")
            return problems
    except (zipfile.BadZipFile, OSError) as exc:
        return [f"{path}: not a readable zip app ({exc})"]


def verify(paths: list[str], site: str | None, cfg: dict, out=None) -> int:
    """`--verify`: 0 when the site's signature checks out with the pinned
    key and every file is one it lists; 1 on anything else."""
    out = out or sys.stdout
    try:
        site = site or cfg.get("site") or site_from_hello(cfg)
    except (HTTPError, urllib.error.URLError, OSError, InsecureServer) as exc:
        print(f"FAILED: could not ask the server for the website's address ({exc}); pass --site", file=out)
        return 1
    if not site:
        print("FAILED: which website? pass --site https://www.layerdeck.net (or link first)", file=out)
        return 1
    try:
        doc = fetch_signature(site)
    except (VerifyError, urllib.error.URLError, OSError, InsecureServer) as exc:
        print(f"FAILED: could not read {site}/downloads/signature.json ({exc})", file=out)
        return 1
    try:
        manifest = check_signature(doc, SIGNING_PUBLIC_KEY)
        trusted = True
    except VerifyError as exc:
        reason, trusted = str(exc), False
        try:
            manifest = parse_manifest(doc.get("manifest", ""))
        except VerifyError:
            manifest = {"version": "", "files": {}}
    if trusted:
        print(f"signature: good, {site} release {manifest['version']}, key {SIGNING_PUBLIC_KEY}", file=out)
        if manifest["version"] and newer(VERSION, manifest["version"]):
            print(f"note: that release is older than this copy ({VERSION})", file=out)
    else:
        print(f"signature: NOT CHECKED: {reason}", file=out)
    failed = 0
    for raw in paths:
        problems = check_file(pathlib.Path(raw), manifest["files"])
        failed += bool(problems)
        if problems:
            print("FAIL  " + "\n      ".join(problems), file=out)
        else:
            print(f"ok    {raw}", file=out)
    if not trusted or failed:
        what = f"{failed} of {len(paths)} files differ" if failed else "the signature could not be checked"
        print(f"FAILED: {what}. Do not use these files.", file=out)
        return 1
    print(f"verified: {len(paths)} file{'s' if len(paths) != 1 else ''} signed by the release", file=out)
    return 0


def verify_main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(
        prog=usage_prog("verify") or "layerdeck_print.py --verify",
        description="Check downloaded files against the site's signed release. Runs nothing.",
    )
    parser.add_argument(
        "paths", nargs="+", metavar="PATH", help="a downloaded layerdeck.pyz, layerdeck_print.py or layerdeck_ams.py"
    )
    parser.add_argument("--site", help="the website, e.g. https://www.layerdeck.net (saved to the config)")
    args = parser.parse_args(argv)
    cfg = load_config()
    site = (args.site or "").rstrip("/") or None
    code = verify(args.paths, site, cfg)
    if site and code == 0:
        remember_site(cfg, site)
        save_config(cfg)
    return code


# --- one-command install: `layerdeck.pyz install` ----------------------------
#
# /install.sh downloads layerdeck.pyz to a temporary folder and runs this from
# there. The download is checked the way an update is checked: the copy that
# is already installed verifies it against the key that copy pins. On a first
# install there is no such copy, so the download checks itself with the key
# it carries. The HTTPS connection to the site is then what you trust, as for
# any first download. Nothing that fails a check is put in place.


def install_main(argv: list[str], run=subprocess.run, out=None, ask=None) -> int:
    out = out or sys.stdout
    parser = argparse.ArgumentParser(
        prog="layerdeck.pyz install",
        description="Check this layerdeck.pyz against the site's signed release and install it (over an "
        "installed copy: update it), check that the server still accepts this computer's link and link it "
        "when not, then start the background service, or restart the installed ones. "
        "`curl --proto '=https' --tlsv1.2 -fsSL https://www.layerdeck.net/install.sh | sh` runs it.",
    )
    parser.add_argument("--site", default=DEFAULT_SITE, help=f"the website (default {DEFAULT_SITE})")
    parser.add_argument("--server", help=f"the Layerdeck API (default {DEFAULT_SERVER}; saved to the config)")
    parser.add_argument("--dir", help="where to install (default ~/layerdeck)")
    parser.add_argument("--no-link", action="store_true", help="install only; link later with `layerdeck.pyz link`")
    parser.add_argument(
        "--allow-downgrade",
        action="store_true",
        help="install a release older than the one already installed (refused otherwise)",
    )
    parser.add_argument("--serial", help="also connect this printer's AMS sync and run it in the background")
    parser.add_argument("--printer-ip", help="the printer's address on your network (with --serial)")
    parser.add_argument("--printer-id", help="the printer's id on Layerdeck, from its page (with --serial)")
    parser.add_argument(
        "--all-printers",
        action="store_true",
        help="set up the AMS sync of every Bambu Lab printer on your account and follow them all in the background",
    )
    background = parser.add_mutually_exclusive_group()
    background.add_argument(
        "--service",
        action="store_true",
        help="run in the background (website tests, updates); the default, kept for older commands",
    )
    background.add_argument("--no-service", action="store_true", help="do not install a background service")
    updates = parser.add_mutually_exclusive_group()
    updates.add_argument(
        "--auto-update", action="store_true", help="install new releases automatically, checked as every update is"
    )
    updates.add_argument("--no-auto-update", action="store_true", help="do not install new releases automatically")
    args = parser.parse_args(argv)
    ask = ask or ask_yes_no

    ams = (args.serial, args.printer_ip, args.printer_id)
    if any(ams) and not all(ams):
        print("install: --serial, --printer-ip and --printer-id go together", file=sys.stderr)
        return 2
    if args.all_printers and any(ams):
        print("install: --all-printers sets up every printer; leave out --serial", file=sys.stderr)
        return 2
    me = bundle_path()
    if me is None:
        print("install: run it from layerdeck.pyz (python3 layerdeck.pyz install)", file=sys.stderr)
        return 2
    site = args.site.rstrip("/")
    server = (args.server or "").rstrip("/")
    try:
        check_server(site)
        if server:
            check_server(server)
    except InsecureServer as exc:
        print(f"install: {exc}", file=sys.stderr)
        return 2

    terminal_section(f"Layerdeck setup · {VERSION}", out)
    terminal_section("Release verification", out)
    target = (pathlib.Path(args.dir).expanduser() if args.dir else pathlib.Path.home() / "layerdeck") / BUNDLE_NAME
    installed = bundle_version(target) if target.is_file() else None
    if target.is_file() and _sha256_file(target) == _sha256_file(me):
        print(f"already up to date: {target} is {VERSION}", file=out)
    else:
        if target.is_file():
            print(f"checking the download with the copy you already run, {target}", file=out)
            out.flush()
            checked = run([sys.executable, str(target), "verify", str(me), "--site", site]).returncode
        else:
            print("first install: the download checks itself with the signing key it carries,", file=out)
            print(f"so the HTTPS connection to {site} is what you trust here", file=out)
            checked = verify([str(me)], site, load_config(), out)
        if checked != 0:
            print("install: the download did not pass the check; nothing was changed", file=sys.stderr)
            return 1
        if target.is_file() and not args.allow_downgrade:
            # A signed release stays signed for good, so an older one would
            # pass every check above. The version inside a verified bundle is
            # part of the signed file.
            release = bundle_version(me)
            if release is None or (installed is not None and newer(installed, release)):
                print(
                    f"install: this release ({release or 'version unreadable'}) is older than the installed copy "
                    f"({installed}); nothing was changed. --allow-downgrade installs it anyway",
                    file=sys.stderr,
                )
                return 1
        replacing = target.is_file()
        _put_in_place(me, target)
        if not replacing:
            print(f"installed {VERSION}: {target}", file=out)
        elif installed == VERSION:
            print(f"reinstalled {VERSION}: {target}", file=out)
        else:
            print(f"updated {installed or 'an unknown version'} {_arrow(out)} {VERSION}: {target}", file=out)

    cfg = load_config()
    remember_site(cfg, site)
    if server and server != cfg.get("server"):
        # A token belongs to the server that issued it.
        cfg["server"] = server
        cfg.pop("token", None)
        cfg.pop("pending_link", None)
    save_config(cfg)

    # A token saved by an earlier install may have been revoked since. Only a
    # 401 says so; an unreachable server says nothing, so the token stays.
    printers = None  # the account's Bambu Lab printers, when the server answered
    if not args.no_link and cfg.get("token"):
        state, detail = check_link(cfg)
        if state == "rejected":
            print("the server no longer accepts this computer's token (revoked?); linking again", file=out)
            cfg.pop("token", None)
            cfg.pop("pending_link", None)
            save_config(cfg)
        elif state == "unknown":
            print(f"install: could not check the link with the server ({detail}); keeping it", file=sys.stderr)
        else:
            print("linked: the server accepts this computer's token", file=out)
            printers = detail
    if not args.no_link and not cfg.get("token"):
        out.flush()
        if run([sys.executable, str(target), "link"]).returncode != 0:
            print(f"install: not linked yet. Approve the code, then run: {command_for('link', program=target)}",
                  file=sys.stderr)  # fmt: skip
            return 1
        state, detail = check_link(load_config())
        printers = detail if state == "ok" else None

    linked = bool(load_config().get("token"))
    had_services = _services_installed()
    note = _service_note() if linked and not args.no_service else None
    steps = []
    by_hand = ""
    if all(ams):
        steps = [
            ("ams", ["ams", "--serial", args.serial, "--printer-ip", args.printer_ip, "--printer-id", args.printer_id])
        ]
        if note:
            by_hand = command_for("ams", "--serial", args.serial, "--watch", program=target)
        elif not args.no_service:
            steps.append(("service install", ["service", "install", "--serial", args.serial, "--now"]))
    elif args.all_printers and not args.no_link:
        steps = [("ams setup", ["ams", "setup"])]
        if note:
            by_hand = command_for("ams", "--all", "--watch", program=target)
        elif not args.no_service:
            steps.append(("service install", ["service", "install", "--all", "--now"]))
    # Without an AMS, a service of its own keeps the link to the website: it
    # answers the Test button and brings updates. Not needed beside an AMS
    # service, which does the same, nor before the computer is linked.
    elif linked and not args.no_service and not had_services:
        if note:
            by_hand = command_for("listen", program=target)
        else:
            steps = [("service install", ["service", "install", "--now"])]
    background = any(name == "service install" for name, _ in steps) or had_services
    auto = True if args.auto_update else False if args.no_auto_update else None
    if auto is None and background and "auto_update" not in load_config():
        out.flush()
        auto = ask(
            "Install new releases automatically? Each is checked with the signing key of the copy you run first.",
            True,
        )
    if auto is not None:
        cfg = load_config()
        cfg["auto_update"] = auto
        save_config(cfg)
    if had_services:
        # A running service still runs the old copy, and may hold a token
        # that was just replaced, until it restarts. Its unit or plist names
        # the installed file, so a restart is enough.
        out.flush()
        run([sys.executable, str(target), "service", "restart"])
    for name, step in steps:
        out.flush()
        if run([sys.executable, str(target), *step]).returncode != 0:
            print(f"install: `{name}` did not finish; run it again: {command_for(*step, program=target)}",
                  file=sys.stderr)  # fmt: skip
            return 1
    if by_hand:
        print(f"{note}. Run it by hand instead, and keep it running:\n    {by_hand}", file=out)
    ams_done = all(ams) or (args.all_printers and bool(steps))
    # With no service manager the by-hand command above replaces the service hint.
    print(install_next_steps(target, ams_done, background or bool(by_hand), out, printers), file=out)
    return 0


def check_link(cfg: dict) -> tuple[str, object]:
    """Whether the server still accepts the saved token, asked with the
    cheapest call a script token may make: ("ok", the account's Bambu Lab
    printers), ("rejected", None) on a 401, or ("unknown", why) when it
    cannot tell."""
    server = cfg.get("server", DEFAULT_SERVER)
    try:
        _, body = request("GET", server, "/v1/bridge/printers", token=cfg.get("token"))
    except HTTPError as exc:
        if exc.status == 401:
            return "rejected", None
        return "unknown", f"it answered {exc.status}"
    except (urllib.error.URLError, OSError, ValueError) as exc:  # InsecureServer is a ValueError
        return "unknown", str(getattr(exc, "reason", exc))
    return "ok", [p for p in body if isinstance(p, dict)] if isinstance(body, list) else []


def _arrow(out) -> str:
    try:
        "→".encode(getattr(out, "encoding", None) or "utf-8")
    except (UnicodeEncodeError, LookupError):
        return "->"
    return "→"


def _service_note() -> str | None:
    """Why no background service can run here (layerdeck_ams.service_manager_note)."""
    import layerdeck_ams  # imports this module, so not at the top

    return layerdeck_ams.service_manager_note()


def _services_installed() -> bool:
    import layerdeck_ams  # imports this module, so not at the top

    try:
        return bool(layerdeck_ams.installed_services(sys.platform, pathlib.Path.home()))
    except ValueError:  # no service on this platform
        return False


def bundle_version(path: pathlib.Path) -> str | None:
    """The VERSION a layerdeck.pyz declares, read without running it; None if
    it cannot be read."""
    try:
        with zipfile.ZipFile(path) as zf:
            source = zf.read("layerdeck_print.py").decode("utf-8", "replace")
    except (OSError, KeyError, zipfile.BadZipFile):
        return None
    found = re.search(r'^VERSION = "([0-9.]+)"$', source, re.M)
    return found.group(1) if found else None


def _put_in_place(source: pathlib.Path, target: pathlib.Path) -> None:
    """Copy source over target atomically. A crash leaves either the old copy
    or the new one, never half of one."""
    target.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=f".{target.name}.", dir=target.parent)
    try:
        with os.fdopen(fd, "wb") as f, source.open("rb") as src:
            shutil.copyfileobj(src, f)
        os.chmod(tmp, 0o755)
        os.replace(tmp, target)
    except OSError:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


# --- updating itself ------------------------------------------------------------
# `layerdeck.pyz update` installs a newer release now; with `--auto on` the
# background service (listen, or the AMS watch) does it once a day. Off unless
# the owner turns it on: a stolen signing key would otherwise reach every
# machine without anyone acting. The download must pass the same check an
# installed copy gives a manual update (verify, with the key this copy pins),
# be strictly newer than the running copy, and replaces the file atomically.
# The services are then restarted so the new code runs.

UPDATE_FIRST_CHECK = 600  # seconds after the service starts
UPDATE_EVERY = 24 * 3600
MAX_BUNDLE_BYTES = 16 << 20


class UpdateError(Exception):
    """An update could not be installed; nothing was changed."""


@contextlib.contextmanager
def _update_lock(folder: pathlib.Path):
    """Yields True for the one process that may update the install folder:
    the AMS watch and the listen service may both run the updater."""
    with open(folder / ".layerdeck-update.lock", "a+") as f:
        try:
            if os.name == "nt":
                import msvcrt

                msvcrt.locking(f.fileno(), msvcrt.LK_NBLCK, 1)
            else:
                import fcntl

                fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            yield False
            return
        yield True  # closing the file releases the lock


def _download_bundle(url: str, folder: pathlib.Path) -> pathlib.Path:
    check_server(url)  # https, or http to this machine
    req = urllib.request.Request(url, headers={"User-Agent": f"{BUNDLE_NAME}/{VERSION}"})
    fd, tmp = tempfile.mkstemp(prefix=f".{BUNDLE_NAME}.download.", dir=folder)
    try:
        # No redirects (_opener): the file comes from the site the copy was
        # installed from, over https.
        with os.fdopen(fd, "wb") as f, _opener.open(req, timeout=HTTP_TIMEOUT) as resp:
            size = 0
            for block in iter(lambda: resp.read(1 << 16), b""):
                size += len(block)
                if size > MAX_BUNDLE_BYTES:
                    raise UpdateError(f"{url} is larger than {MAX_BUNDLE_BYTES} bytes")
                f.write(block)
    except BaseException:
        os.unlink(tmp)
        raise
    return pathlib.Path(tmp)


def self_update(cfg: dict, out=None) -> str | None:
    """Install the newer release the site serves over the running
    layerdeck.pyz. Returns its version, or None when there is nothing to do
    (up to date, or another process is updating). Raises UpdateError, or a
    network error, with nothing changed."""
    bundle = bundle_path()
    if bundle is None:
        raise UpdateError("only layerdeck.pyz updates itself; download the plain scripts again by hand")
    site = cfg.get("site") or site_from_hello(cfg)
    if not site:
        raise UpdateError("which website? link this computer first")
    site = site.rstrip("/")
    latest = check_version(f"{site}/downloads/versions.json", BUNDLE_NAME, VERSION)
    if not latest:
        return None
    with _update_lock(bundle.parent) as mine:
        installed = bundle_version(bundle)
        if not mine or (installed and not newer(latest, installed)):
            return None  # another process has it, or has already put it in place
        tmp = _download_bundle(f"{site}/downloads/{BUNDLE_NAME}", bundle.parent)
        try:
            report = io.StringIO()
            if verify([str(tmp)], site, cfg, report) != 0:
                lines = report.getvalue().strip().splitlines()
                raise UpdateError("the download did not pass the check: " + " / ".join(lines[-3:]))
            got = bundle_version(tmp)
            if got is None or not newer(got, VERSION):
                raise UpdateError(f"the download is {got or 'of no readable version'}, not newer than {VERSION}")
            _put_in_place(tmp, bundle)
        finally:
            try:
                os.unlink(tmp)
            except OSError:
                pass
    if out:
        print(report.getvalue(), end="", file=out)
    return got


def restart_services(bundle: pathlib.Path, wait: bool) -> None:
    """Restart every installed Layerdeck service with the copy at bundle. From
    inside a service the restart runs detached, so stopping this service
    does not stop the restart of the others."""
    argv = [sys.executable, str(bundle), "service", "restart"]
    if wait:
        subprocess.run(argv, check=False)
    elif os.name == "nt":
        flags = getattr(subprocess, "DETACHED_PROCESS", 0) | getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)
        subprocess.Popen(argv, stdin=subprocess.DEVNULL, creationflags=flags)
    else:
        subprocess.Popen(argv, stdin=subprocess.DEVNULL, start_new_session=True)


def update_loop(stop: threading.Event) -> None:
    """The background updater: once a day, when the config says auto_update.
    The config is read each time, so `update --auto on|off` needs no restart."""
    if bundle_path() is None or stop.wait(UPDATE_FIRST_CHECK):
        return
    while True:
        if load_config().get("auto_update") is True:
            try:
                got = self_update(load_config())
                if got:
                    log.warning("updated to %s; restarting the services", got)
                    print(f"updated to {BUNDLE_NAME} {got}; restarting the services", file=sys.stderr)
                    restart_services(bundle_path(), wait=False)
            except (UpdateError, HTTPError, urllib.error.URLError, OSError, InsecureServer, ValueError) as exc:
                log.warning("automatic update failed: %s", exc)
                print(f"automatic update failed, nothing was changed: {exc}", file=sys.stderr)
        if stop.wait(UPDATE_EVERY):
            return


def update_main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(
        prog="layerdeck.pyz update",
        description="Install the newest release now, checked with the signing key this copy pins, and restart "
        "the background services. --auto on lets the background service do this once a day.",
    )
    parser.add_argument("--check", action="store_true", help="only say whether a newer release is out")
    parser.add_argument("--auto", choices=("on", "off"), help="turn automatic daily updates on or off")
    args = parser.parse_args(argv)
    cfg = load_config()
    if args.auto:
        cfg["auto_update"] = args.auto == "on"
        save_config(cfg)
        if args.auto == "on":
            print("automatic updates are on: the background service checks once a day")
        else:
            print("automatic updates are off")
        return 0
    site = (cfg.get("site") or "").rstrip("/")
    try:
        if args.check:
            latest = check_version(f"{site or DEFAULT_SITE}/downloads/versions.json", BUNDLE_NAME, VERSION)
            print(f"{BUNDLE_NAME} {latest} is available (you have {VERSION})" if latest else f"{VERSION} is the newest")
            return 0
        got = self_update(cfg, out=sys.stdout)
    except (UpdateError, HTTPError, urllib.error.URLError, OSError, InsecureServer, ValueError) as exc:
        print(f"update: {exc}; nothing was changed", file=sys.stderr)
        return 1
    if not got:
        print(f"{VERSION} is the newest")
        return 0
    print(f"updated to {got}")
    restart_services(bundle_path(), wait=True)
    return 0


def ask_yes_no(question: str, default: bool) -> bool | None:
    """A yes or no from the person at the terminal; None when there is none."""
    if not sys.stdin or not sys.stdin.isatty():
        return None
    try:
        answer = input(f"{question} [{'Y/n' if default else 'y/N'}] ").strip().lower()
    except EOFError:
        return None
    return default if not answer else answer in ("y", "yes")


def install_next_steps(
    target: pathlib.Path, ams_done: bool, background: bool = False, out=None, printers: list | None = None
) -> str:
    """Show the slicer setup and the commands still useful after installation.
    printers: the account's Bambu Lab printers when the server listed them;
    the AMS step then names the ones this computer does not sync yet, or is
    left out when there are none."""

    # Use the interpreter running this install, including machines with only
    # `python` on PATH. The bundle path may contain spaces.
    def command(*words: str) -> str:
        return command_for(*words, program=target.resolve(), python=sys.executable or "python3")

    def heading(title: str) -> str:
        return terminal_title(title, out) if out is not None else title

    lines = [
        "",
        heading("Slicer setup"),
        "  In Bambu Studio or OrcaSlicer, open Process > Others > Post-processing scripts.",
        "  Add this command so every slice records its print:",
        f"    {command()}",
    ]
    if not background:
        lines += [
            "",
            heading("Website connection"),
            "  Run in the background to answer the website's Test button:",
            f"    {command('service', 'install', '--now')}",
        ]
    lines += ["", heading("Updates"), f"    {command('update')}"]
    if ams_done:
        return "\n".join(lines)
    if printers is None:  # the account could not be read: say what to do in general
        lines += [
            "",
            heading("Bambu Lab AMS"),
            "  Set up your printers, then follow them in the background:",
            f"    {command('ams', 'setup')}",
            f"    {command('service', 'install', '--all', '--now')}",
        ]
        return "\n".join(lines)
    synced = {
        e.get("printer_id")
        for e in (load_config().get("ams_printers") or {}).values()
        if isinstance(e, dict) and e.get("access_code")
    }
    waiting = [p for p in printers if p.get("id") not in synced]
    if waiting:
        names = ", ".join(str(p.get("name") or p.get("serial") or p.get("id")) for p in waiting)
        lines += [
            "",
            heading("Next step"),
            f"  Sync the AMS of {names}: {command('ams', 'setup')} && "
            f"{command('service', 'install', '--all', '--now')}",
        ]
    return "\n".join(lines)


def setup_logging() -> None:
    path = os.environ.get("LAYERDECK_LOG") or str(install_dir() / "layerdeck_print.log")
    old_handlers = log.handlers[:]
    # FileHandler opens the file eagerly, so an unwritable path raises OSError.
    # setup_logging() runs before main()'s catch-all, so a failure here would
    # escape and fail the slice — the one outcome the invariant forbids. Fall
    # back to a NullHandler and carry on; logging is best-effort, the slice is
    # not.
    try:
        handler: logging.Handler = logging.FileHandler(path)
        handler.setFormatter(logging.Formatter("%(asctime)s %(levelname)s %(message)s"))
    except OSError:
        handler = logging.NullHandler()
    log.handlers[:] = [handler]
    for old_handler in old_handlers:
        if old_handler is not handler:
            try:
                old_handler.close()
            except Exception:  # noqa: BLE001 — handler cleanup must not fail the slice
                pass
    log.setLevel(logging.INFO)


def main(argv: list[str] | None = None) -> int:
    argv = list(sys.argv[1:] if argv is None else argv)
    if argv[:1] == ["outbox"]:  # its own parser: list, flush, clear
        setup_logging()
        return outbox_main(argv[1:])
    if "--verify" in argv:  # its own parser: PATH... and --site, in any order
        return verify_main([a for a in argv if a != "--verify"])
    parser = argparse.ArgumentParser(
        prog=usage_prog("print"), description=usage_text(__doc__), formatter_class=argparse.RawDescriptionHelpFormatter
    )
    parser.add_argument("gcode", nargs="?", help="the G-code file the slicer just wrote")
    parser.add_argument("--server", help="Layerdeck server URL (saved to the config)")
    parser.add_argument("--link", action="store_true", help="link this machine to your account and exit")
    parser.add_argument("--dry-run", action="store_true", help="print the payload, post nothing")
    parser.add_argument("--flush", action="store_true", help="print the purge estimate and advice, post nothing")
    parser.add_argument(
        "--preview",
        metavar="OUT",
        help="write the preview the print would carry (the slicer's thumbnail, else one drawn from the toolpath) "
        "to OUT, post nothing",
    )
    parser.add_argument(
        "--listen",
        action="store_true",
        help="stay connected: answer the website's Test button and say when a newer version is out",
    )
    parser.add_argument(
        "--verify",
        nargs="+",
        metavar="PATH",
        help="check downloaded files against the site's signed release (with --site URL); runs nothing",
    )
    args = parser.parse_args(argv)
    setup_logging()

    cfg = load_config()
    if args.server:
        cfg["server"] = args.server
        save_config(cfg)

    if args.link:
        # The explicit path may fail loudly and it polls: a person or a script
        # asked, so unlike the slicer hook it waits for approval.
        try:
            token = link_interactive(cfg, int(os.environ.get("LAYERDECK_LINK_WAIT", DEFAULT_LINK_WAIT)))
        except (HTTPError, urllib.error.URLError, OSError) as exc:
            print(f"link failed: {exc}", file=sys.stderr)
            return 1
        if not token:
            print(f"not approved yet; approve it in the browser, then run: {command_for('link')}", file=sys.stderr)
            return 1
        print("linked", file=sys.stderr)
        return 0

    if args.listen:
        print(
            f"{script_name('layerdeck_print.py')} {VERSION} listening for website tests; Ctrl-C to stop",
            file=sys.stderr,
        )
        try:
            listen_events(script_name("layerdeck_print.py"), VERSION)
        except KeyboardInterrupt:
            pass
        return 0

    if not args.gcode:
        parser.print_usage(file=sys.stderr)
        return 0  # a misconfigured hook must still not fail the slice

    if args.preview:
        return write_preview(pathlib.Path(args.gcode), pathlib.Path(args.preview))

    if args.flush:
        try:
            print(format_flush(payload_and_flush(pathlib.Path(args.gcode))[1]))
        except OSError as exc:
            print(f"cannot read {args.gcode}: {exc}", file=sys.stderr)
            return 1
        return 0

    # From here on nothing may raise: the slicer treats a non-zero exit as a
    # failed post-processing step and discards the G-code.
    try:
        submit(cfg, pathlib.Path(args.gcode), args.dry_run)
    except HTTPError as exc:
        if exc.status == 401:
            log.warning("%s", rejected_token_message())
        else:
            log.warning("the server answered %s: %s", exc.status, exc.body)
    except InsecureServer as exc:
        log.warning("%s", exc)
    except (urllib.error.URLError, OSError) as exc:
        log.warning("could not reach the server: %s", exc)
    except Exception:  # noqa: BLE001 — the one place a blanket catch is right
        log.exception("unexpected failure; the G-code is untouched")
    return 0


if __name__ == "__main__":
    sys.exit(main())
