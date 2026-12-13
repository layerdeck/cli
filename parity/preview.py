"""Writes the plate preview goldens from the frozen bridge reference
(parity/reference/bridge, Python 1.6.13 at material 94ad47cc).
parity/golden.sh runs it after bridge.py.

testdata/preview/<case>.3mf are made here, the same bytes every time: every
member is stored (no compression, so no zlib version changes them), with a
fixed date. For each, testdata/golden/preview/<case>.json records what
plate_evidence finds for each gcode_file in GCODE_FILES: the member, the
PNG's SHA-256 and filament_g, or the error. candidates.json records
preview_candidates for each case of CANDIDATES, and listing.json what
find_in_listing picks from each listing of LISTINGS.
"""

import hashlib
import io
import json
import logging
import pathlib
import struct
import sys
import zipfile
import zlib

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path[:0] = [str(ROOT / "parity" / "reference" / "bridge")]

import layerdeck_ams as ams  # noqa: E402
import layerdeck_print as ld  # noqa: E402

GCODE_FILES = ["", "/data/Metadata/plate_1.gcode", "/data/Metadata/plate_2.gcode"]

CANDIDATES = [
    ("/data/Metadata/plate_2.gcode", "Cube"),
    ("/sdcard/cache/Cube.gcode.3mf", "Cube"),
    ("/mnt/sdcard/x.3mf", ""),
    ("/media/sdcard/y.3mf", "y"),
    ("Cube.gcode.3mf", ""),
    ("https://cloud.example/files/Cube.gcode.3mf?sig=abc", ""),
    ("https://cloud.example/files/report.pdf", "Report"),
    ("", "Cube.gcode.3mf"),
    ("", "Cube.3MF"),
    ("", "Nuts &amp; bolts"),
    ("", "&lt;tag&gt; it&#39;s caf&#xe9;"),
    ("", "Fish &amp chips"),
    ("", "a &notanentity; b"),
    ("Job.gcode.3mf", "Nuts &amp; bolts"),
    ("", "  Spaced name  "),
    ("", "a\r\nDELE /x"),
    ("", "../etc"),
    ("", "dir/name"),
    ("/cache/../x.3mf", ""),
    ("/cache/a\x00b.3mf", ""),
    ("", ""),
    ("   ", "   "),
    ("/data/Metadata/plate_1.gcode", "Ärger über Öl"),
]

LISTINGS = [
    ("Cube", {"/cache": ["other.3mf", "CUBE.gcode.3mf"], "/": []}),
    ("Cube", {"/cache": [], "/": ["Cube.3mf", "cube.gcode.3mf"]}),
    ("Cube", {"/cache": ["Cube.gcode"], "/": ["Cube.txt"]}),
    ("Nuts &amp; bolts", {"/cache": ["nuts & bolts.gcode.3mf"], "/": []}),
    ("Nuts &amp; bolts", {"/cache": ["Nuts &amp; bolts.3mf"], "/": []}),
    ("Cube.gcode.3mf", {"/cache": ["cube.3mf"], "/": []}),
    ("", {"/cache": ["x.3mf"], "/": []}),
    ("Cube", {"/cache": ["../Cube.3mf"], "/": ["Cube\r\n.3mf", "Cube.3mf"]}),
]

DATE = (2025, 1, 1, 0, 0, 0)


def png(tag: bytes = b"", width: int = 512, height: int = 512, pad: int = 0) -> bytes:
    ihdr = struct.pack(">IIBBBBB", width, height, 8, 6, 0, 0, 0)
    chunk = struct.pack(">I", len(ihdr)) + b"IHDR" + ihdr + struct.pack(">I", zlib.crc32(b"IHDR" + ihdr))
    return ams.PNG_MAGIC + chunk + tag + b"\0" * pad


def slice_info(*plates: str) -> bytes:
    return ('<?xml version="1.0" encoding="UTF-8"?>\n<config>\n' + "\n".join(plates) + "\n</config>\n").encode()


def plate(index, filaments) -> str:
    meta = f'<metadata key="index" value="{index}"/>' if index is not None else ""
    fils = "".join(f'<filament id="{i}" type="PLA" used_g="{g}"/>' for i, g in filaments)
    return f"  <plate>{meta}{fils}</plate>"


CASES = {
    "one_plate": {
        "Metadata/plate_1.gcode": b"G28\n",
        "Metadata/plate_1.png": png(b"one"),
        "Metadata/slice_info.config": slice_info(plate(1, [(1, "10.5"), (2, "3.25")])),
    },
    "two_plates": {
        "Metadata/plate_2.gcode": b"G28\n",
        "Metadata/plate_1.png": png(b"one"),
        "Metadata/plate_2.png": png(b"two"),
        "Metadata/plate_2_small.png": png(b"two small"),
        "Metadata/slice_info.config": slice_info(plate(1, [(1, "99")]), plate(2, [(3, "12.35")])),
    },
    "small_only": {
        "Metadata/plate_1_small.png": png(b"small"),
        "Metadata/top_1.png": png(b"top"),
    },
    "oversized": {
        "Metadata/plate_1.png": png(pad=ld.MAX_PREVIEW_BYTES),
        "Metadata/plate_1_small.png": b"not a png",
        "Metadata/top_1.png": png(b"top"),
    },
    "grams_only": {
        "Metadata/plate_1.gcode": b"G28\n",
        "Metadata/slice_info.config": slice_info(plate(None, [(1, "4.5"), (3, " 7 ")])),
    },
    "bad_slice_info": {
        "Metadata/plate_1.png": png(b"one"),
        "Metadata/slice_info.config": b"<config><plate><filament id='1' used_g='3'></plate></config>",
    },
    "doctype": {
        "Metadata/plate_1.png": png(b"one"),
        "Metadata/slice_info.config": b'<!DOCTYPE config [<!ENTITY g "5">]>'
        + slice_info(plate(1, [(1, "&g;")])),
    },
    "duplicate_filament": {
        "Metadata/plate_1.gcode": b"G28\n",
        "Metadata/slice_info.config": slice_info(plate(1, [(1, "2"), (1, "3")])),
    },
    "zero_grams": {
        "Metadata/plate_1.png": png(b"one"),
        "Metadata/slice_info.config": slice_info(plate(1, [(1, "0"), (2, "0.0")])),
    },
    "out_of_range": {
        "Metadata/plate_1.png": png(b"one"),
        "Metadata/slice_info.config": slice_info(plate(1, [(65, "2")])),
    },
    "nothing": {
        "Metadata/plate_1.gcode": b"G28\n",
        "Metadata/pick_1.png": png(),
    },
}


def three_mf(members: dict[str, bytes]) -> bytes:
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as zf:
        for name, data in {"[Content_Types].xml": b"<Types/>", **members}.items():
            info = zipfile.ZipInfo(name, date_time=DATE)
            info.compress_type = zipfile.ZIP_STORED
            info.create_system = 3  # Unix, whatever system makes it
            info.external_attr = 0o644 << 16
            zf.writestr(info, data)
    return buf.getvalue()


class Listing:
    def __init__(self, folders):
        self.folders = folders

    def listdir(self, path):
        return list(self.folders.get(path, []))


def evidence(data: bytes, gcode_file: str) -> dict:
    with zipfile.ZipFile(io.BytesIO(data)) as zf:
        try:
            got = ams.plate_evidence(zf, gcode_file)
        except ams.PreviewError as exc:
            return {"gcode_file": gcode_file, "error": str(exc)}
    return {
        "gcode_file": gcode_file,
        "member": got["member"],
        "png_sha256": hashlib.sha256(got["png"]).hexdigest() if got["png"] else "",
        "filament_g": got["filament_g"],
    }


def write(path: pathlib.Path, value) -> None:
    path.write_text(json.dumps(value, indent=1, sort_keys=True, ensure_ascii=False) + "\n", encoding="utf-8")


def main():
    logging.disable(logging.CRITICAL)  # extract_preview logs what it skips
    fixtures = ROOT / "testdata" / "preview"
    fixtures.mkdir(parents=True, exist_ok=True)
    for old in fixtures.glob("*.3mf"):
        old.unlink()
    out = ROOT / "testdata" / "golden" / "preview"
    out.mkdir(parents=True, exist_ok=True)
    for name, members in sorted(CASES.items()):
        data = three_mf(members)
        (fixtures / f"{name}.3mf").write_bytes(data)
        write(out / f"{name}.json", [evidence(data, g) for g in GCODE_FILES])
    write(
        out / "candidates.json",
        [{"gcode_file": g, "subtask_name": s, "candidates": ams.preview_candidates(g, s)} for g, s in CANDIDATES],
    )
    write(
        out / "listing.json",
        [{"subtask_name": s, "listing": f, "found": ams.find_in_listing(Listing(f), s)} for s, f in LISTINGS],
    )


if __name__ == "__main__":
    main()
