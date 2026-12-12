# What the Bambu spike found

One printer so far: a Bambu Lab P2S with an AMS 2 Pro and the P2 filament
buffer, firmware 01.03.00.00, run on 2026-12-12 from Linux. The report is
[`testdata/bambu/spike-p2s-01.03.00.00.json`](../../testdata/bambu/spike-p2s-01.03.00.00.json).
No filament load was captured: the owner chose to skip Task 7, so plan 2b
works from the Python bridge's captures.

**Verdict: the gate passes for MQTT and the FTPS session (Decision 2).** The
three FTPS file checks in the gate were skipped, not failed. A job sent from
Bambu Studio goes to the P2S's internal storage, and its FTPS server shows
nothing there: every folder the spike lists is empty, and the printer reports
`sdcard: false`. Plate images over FTPS are unavailable on this printer, as
they are for the Python bridge today.

| Check | Gate | P2S 01.03.00.00 |
| --- | --- | --- |
| `net.discovery` | | info: no announcement heard in 8 s; `--host` used |
| `mqtt.tls` | yes | pass: TLS 1.3, `TLS_AES_256_GCM_SHA384`, issuer "BBL Device CA N7-V2", valid until 2036-03-18 |
| `mqtt.login` | yes | pass |
| `mqtt.status` | yes | pass: a status came in answer to `pushall` |
| `mqtt.fields` | | info: 99 fields; `gcode_start_time` and `vt_tray` missing |
| `mqtt.slots` | | info: AMS unit 0, trays 0–3, `tray_now` 2, `vir_slot` id 255 |
| `mqtt.ams_full` | | info: a full AMS report |
| `mqtt.get_version` | yes | pass: 7 modules (P2S, AMS 2 Pro, filament buffer, 4 internal boards) |
| `mqtt.clients` | | info: 2 of 2 extra connections accepted |
| `mqtt.tls13` | | info: TLS 1.3 offered |
| `ftps.tls` | yes | pass: TLS 1.2, `TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384` |
| `ftps.login` | yes | pass: `USER`, `PASS`, `PBSZ 0`, `PROT P`, `TYPE I` |
| `ftps.resume` | yes | pass: the data connection resumed the control connection's session |
| `ftps.list` | | info: `/`, `/cache`, `/data`, `/sdcard` empty or missing |
| `ftps.nlst` | | info: `NLST /` gave 0 names |
| `ftps.missing` | | info: `RETR` of a missing file timed out in the data handshake instead of a 550 |
| `ftps.rest` | | info: `REST` accepted |
| `ftps.size` | | skip: no file |
| `ftps.retr` | yes | skip: no file |
| `ftps.range_end` | yes | skip: no file |
| `ftps.range_early` | yes | skip: no file |
| `ftps.plate` | | info: no `.3mf` to read |
| `ftps.cert` | | info: the FTPS certificate is the MQTT one |

## Answers

1. **Minimum TLS version.** MQTT negotiated TLS 1.3 and FTPS TLS 1.2
   (`mqtt.tls`, `ftps.tls`, `mqtt.tls13`). The driver can require TLS 1.2.
2. **Ciphers.** Go's default suites were enough on both ports. `--legacy-ciphers`
   was not needed (`mqtt.tls`, `ftps.tls`).
3. **Session resumption.** Every data connection resumed the control
   connection's TLS session (`ftps.resume`; the four data handshakes in the
   report say `resumed: true`). One `ClientSessionCache` with the same
   `ServerName` works.
4. **Closing.** Not settled: with no file on the printer, `ftps.range_end` and
   `ftps.range_early` were skipped. They stay verified against the fake
   printer only.
5. **Certificates.** The FTPS server presents the MQTT certificate, so one pin
   covers both (`ftps.cert`).
6. **`SIZE`, `REST`, `NLST`.** `REST` is accepted (`ftps.rest`) and `NLST`
   answers (`ftps.nlst`, 0 names). `SIZE` was not tried (`ftps.size`, no
   file). A missing file is not refused with 550: its data handshake times out
   (`ftps.missing`), so the driver treats any refusal or timeout as "missing",
   and bounds it with its own deadline.
7. **The job file.** A job sent from Studio lives on the P2S's internal
   storage, which FTPS does not show: `/`, `/cache`, `/data` and `/sdcard` are
   empty, and the status says `sdcard: false` (`ftps.list`, `ftps.plate`).
   Whether a microSD card or USB drive changes this is not known. The status's
   `file` names the plate's G-code inside the job (`/data/Metadata/plate_1.gcode`),
   with `print_type` `local`.
8. **Fields.** The watched fields are present except `gcode_start_time` and
   `vt_tray` (`mqtt.fields`). The external spool is reported under `vir_slot`,
   id 255, not `vt_tray`. With one AMS, `tray_now` was 2 during a print
   (`mqtt.slots`); with one unit a flat index and the tray's own number are
   the same, so the flat index stays unverified. An AMS HT and a second AMS
   were not available to test.
9. **Connections.** The printer accepted 2 more MQTT connections while one was
   open, so 3 at once (`mqtt.clients`). More were not tried.
10. **Filament load.** Not captured (Task 7 skipped by the owner).

## What changes for the driver

- **Address fallback.** No announcement was heard on this network, with
  Bambu Studio closed and the Python bridge stopped. The driver must take a
  typed address and keep it, not rely on SSDP alone.
- **External spool.** Read `vir_slot` (here only id 255) where `vt_tray` is
  missing, as Python's `_merge_external` does.
- **No `gcode_start_time`.** Port Python's `job_start_time` fallback: a job
  first seen at 0 % starts when it is seen, and one first seen under way is
  dated back from `mc_percent` and `mc_remaining_time`.
- **Previews.** No FTPS route on a P2S printing from internal storage. Build
  the preview part against the fake printer, mark it unverified, and keep the
  slicer hook's own preview as the source.
- **Missing files.** Treat a data-handshake timeout as "missing", with a short
  deadline, not as a broken printer.
- **One pin** for MQTT and FTPS.
