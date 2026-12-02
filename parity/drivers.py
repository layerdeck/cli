"""Writes the goldens that are not --dry-run or --flush output, from the
frozen reference. parity/golden.sh runs it after cases.py:

- testdata/golden/<case>.request.json: the bytes submit() POSTs to
  /v1/prints for each G-code file, captured by a loopback server;
- testdata/golden/names.json: slice_names over every name case;
- testdata/golden/redact.json: redact_args over the cases of
  script/test_launch_info.py;
- testdata/golden/stream_query.txt: the query of the GET listen_events
  sends, captured by a loopback server, with and without an outbox;
- testdata/python/: a config.json and an outbox as Python 1.6.12 writes
  them, for the Go import. Times are fixed, so the bytes never change.
"""

import contextlib
import http.server
import itertools
import json
import os
import pathlib
import shutil
import sys
import tempfile
import threading
from unittest import mock

ROOT = pathlib.Path(__file__).resolve().parent.parent
sys.path[:0] = [str(ROOT / "parity" / "reference"), str(ROOT / "parity")]
# The reference builds its opener when it is imported, from the proxy
# variables: one would carry the loopback requests below somewhere else.
for name in [k for k in os.environ if k.lower().endswith("_proxy")]:
    del os.environ[name]

import cases  # noqa: E402
import layerdeck_print as ld  # noqa: E402

GOLDEN = ROOT / "testdata" / "golden"
NAMES = ROOT / "testdata" / "names"
PYTHON = ROOT / "testdata" / "python"
SERVER = "https://api.layerdeck.net"
TOKEN = "mat_test_token"
SLICED_AT = "2026-12-02T08:53:40Z"  # sliced_at in every .request.json

# Redaction.CASES in script/test_launch_info.py: the arguments in.
REDACT = [
    ["listen"],
    ["ams", "--serial", "01P00A391800123", "--watch"],
    ["ams", "--all", "--watch"],
    ["ams", "--printer-ip", "192.168.1.50"],
    ["ams", "--printer-ip=192.168.1.50"],
    ["ams", "--host", "printer.lan"],
    ["x", "10.0.0.7"],
    ["x", "fe80::1"],
    ["ams", "--access-code", "12345678"],
    ["x", "--token=abc"],
    ["x", "--api-key", "k"],
    ["x", "--password", "p"],
    ["x", "--client-secret", "s"],
    ["x", "--auth", "a"],
    ["ams", "--printer-id", "4f0c7a52"],
    ["link", "--server", "https://u:p@api.example/v1?x=1"],
    ["link", "--server=http://127.0.0.1:8080"],
    ["print", "/home/alice/prints/plate.gcode"],
    ["ams", "--ca-file", "C:\\Users\\alice\\ca.pem"],
    ["x", "--token"],
    ["print", "--config", "/home/alice/.config/layerdeck/config.v2.json", "/tmp/.12494.0.gcode"],
    ["x", "[::1]:8080", "https://api.example:8443/path", "plain-word"],
]

# The values listen_events is given for the stream query. The query's keys
# and their order are the reference's own: only the values are fixed.
QUERY = {
    "script": "layerdeck",
    "version": "2.0.0-alpha.1",
    "hostname": "bench-pi.local",  # socket.gethostname(); host_label() makes it bench-pi
    "command": "layerdeck listen --server https://api.example",
    "runner": "terminal",
    "pid": 4242,
    "started_at": "2026-12-02T08:53:40Z",
}


class Recorder(http.server.BaseHTTPRequestHandler):
    """A loopback API that records every request. A print is created (201);
    the event stream is refused (401) after the listener is told to stop."""

    seen: list = []
    stop: threading.Event | None = None

    def _record(self) -> None:
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        Recorder.seen.append({"method": self.command, "path": self.path, "headers": dict(self.headers), "body": body})

    def _answer(self, status: int, data: bytes) -> None:
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self) -> None:  # noqa: N802
        self._record()
        self._answer(201, b'{"id":"p1"}')

    def do_GET(self) -> None:  # noqa: N802
        self._record()
        if Recorder.stop is not None:
            Recorder.stop.set()
        self._answer(401, b'{"error":{"message":"refused"}}')

    def log_message(self, *args) -> None:
        pass


@contextlib.contextmanager
def recorder():
    """A Recorder on 127.0.0.1 and a config.json that points at it."""
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Recorder)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    try:
        with tempfile.TemporaryDirectory() as tmp:
            os.environ["LAYERDECK_CONFIG"] = str(pathlib.Path(tmp) / "config.json")
            cfg = {"server": f"http://127.0.0.1:{srv.server_address[1]}", "token": TOKEN}
            ld.save_config(cfg)
            Recorder.seen.clear()
            yield cfg
    finally:
        os.environ.pop("LAYERDECK_CONFIG", None)
        srv.shutdown()
        srv.server_close()


def gcode_files() -> list:
    """The G-code files golden.sh runs --dry-run and --flush over."""
    return sorted(ROOT.glob("testdata/*.gcode")) + sorted(ROOT.glob("testdata/parity/*.gcode"))


def requests() -> int:
    """For each G-code file, what submit() sends: payload_and_flush,
    fit_body, sliced_at, outbox_put and flush_outbox, as the hook runs them."""
    os.environ.pop("SLIC3R_PP_OUTPUT_NAME", None)
    for gcode in gcode_files():
        with recorder() as cfg, mock.patch.object(ld, "_now_utc", return_value=SLICED_AT):
            ld.submit(cfg, gcode, False)
            posts = [r for r in Recorder.seen if r["method"] == "POST" and r["path"] == "/v1/prints"]
        if len(posts) != 1:
            raise SystemExit(f"{gcode.name}: {len(posts)} POSTs to /v1/prints, want 1")
        if posts[0]["headers"].get("Content-Type") != "application/json":
            raise SystemExit(f"{gcode.name}: Content-Type {posts[0]['headers'].get('Content-Type')!r}")
        (GOLDEN / f"{gcode.stem}.request.json").write_bytes(posts[0]["body"])
    return len(gcode_files())


def stream_queries() -> list:
    """The query of the GET /v1/bridge/events request listen_events sends,
    with 3 items waiting and with none."""
    lines = []
    for waiting in (3, 0):
        Recorder.stop = threading.Event()
        with (
            recorder(),
            mock.patch.multiple(
                ld,
                update_loop=lambda stop: None,
                start_outbox_loop=lambda stop: threading.Event(),
                outbox_count=lambda: waiting,  # noqa: B023 — used inside this round
                launch_command=lambda argv=None: QUERY["command"],
                launch_runner=lambda environ=None, stdin=None: QUERY["runner"],
                STARTED_AT=QUERY["started_at"],
            ),
            mock.patch.object(ld.socket, "gethostname", return_value=QUERY["hostname"]),
            mock.patch.object(ld.os, "getpid", return_value=QUERY["pid"]),
            contextlib.redirect_stderr(open(os.devnull, "w")),  # noqa: SIM115 — the "token refused" line
        ):
            ld.listen_events(QUERY["script"], QUERY["version"], stop=Recorder.stop)
            gets = [r for r in Recorder.seen if r["method"] == "GET"]
        Recorder.stop = None
        if len(gets) != 1:
            raise SystemExit(f"listen_events sent {len(gets)} GETs, want 1")
        path, _, query = gets[0]["path"].partition("?")
        headers = gets[0]["headers"]
        want = {"Accept": "text/event-stream", "Authorization": f"Bearer {TOKEN}"}
        if path != "/v1/bridge/events" or any(headers.get(k) != v for k, v in want.items()):
            raise SystemExit(f"listen_events sent GET {path} with {headers}")
        lines.append(query)
    return lines


def names() -> list:
    out = []
    for case in cases.name_cases()[1]:
        gcode = NAMES / case["gcode"]
        value = {"$GCODE": str(gcode), "": None}.get(case["output_name"], case["output_name"])
        os.environ.pop("SLIC3R_PP_OUTPUT_NAME", None)
        if value is not None:
            os.environ["SLIC3R_PP_OUTPUT_NAME"] = value
        project, plate = ld.slice_names(gcode)
        out.append({**case, "project": project, "plate": plate})
    os.environ.pop("SLIC3R_PP_OUTPUT_NAME", None)
    return out


def python_files() -> None:
    shutil.rmtree(PYTHON, ignore_errors=True)
    PYTHON.mkdir(parents=True)
    os.environ["LAYERDECK_CONFIG"] = str(PYTHON / "config.json")
    ld.save_config(
        {
            "server": SERVER,
            "token": TOKEN,
            "site": "https://www.layerdeck.net",
            "pending_link": {"code": "ABCD2345", "claim_secret": "s3cret"},
            "auto_update": True,
            "ams_preview": False,
            "ams_printers": {
                "01P00A391800123": {
                    "ip": "192.168.1.50",
                    "printer_id": "4f0c7a52",
                    "ams_model": "AMS 2 Pro",
                    "access_code": "12345678",
                    "cert_sha256": "ab" * 32,
                    "ftps_cert_sha256": "cd" * 32,
                    "note": "a key the Go client does not know",
                }
            },
            "future_key": {"kept": True},
        }
    )
    stamps = itertools.count(1764583200000000000, 1000)
    ld._outbox_seq[0] = 0  # requests() moved it to the real clock
    with (
        mock.patch.object(ld, "_now_utc", return_value="2026-12-01T10:00:00Z"),
        mock.patch.object(ld.time, "time_ns", side_effect=lambda: next(stamps)),
    ):
        ld.outbox_put(
            "print", "abc123\nPlate 1", "POST", "/v1/prints",
            {"source": "script", "gcode_hash": "abc123", "plate_name": "Plate 1", "sliced_at": "2026-12-01T10:00:00Z"},
            SERVER, label="Benchy Plate 1",
        )  # fmt: skip
        ld.outbox_put(
            "event", "4f0c7a52/7/started", "POST", "/v1/printers/4f0c7a52/print-events",
            {"task_id": "7", "state": "started"}, SERVER, label="Benchy started", group="4f0c7a52/7",
        )  # fmt: skip
        ld.outbox_put(
            "print", "old999\n", "POST", "/v1/prints", {"source": "script", "gcode_hash": "old999"},
            "https://old.example", label="old999",
        )  # fmt: skip
        refused = ld.outbox_put(
            "print", "bad\n", "POST", "/v1/prints", {"source": "script", "gcode_hash": "bad"}, SERVER, label="bad"
        )
        ld._reject(refused, ld.read_item(refused), 422, {"error": {"message": "bad consumptions"}})
    os.environ.pop("LAYERDECK_CONFIG")


def main() -> None:
    GOLDEN.mkdir(parents=True, exist_ok=True)
    sent = requests()
    (GOLDEN / "names.json").write_text(json.dumps(names(), indent=1) + "\n")
    redacted = [{"args": a, "redacted": ld.redact_args(a)} for a in REDACT]
    (GOLDEN / "redact.json").write_text(json.dumps(redacted, indent=1) + "\n")
    (GOLDEN / "stream_query.txt").write_text("\n".join(stream_queries()) + "\n")
    python_files()
    print(f"wrote {sent} request bodies, names.json, redact.json, stream_query.txt and testdata/python", file=sys.stderr)


if __name__ == "__main__":
    main()
