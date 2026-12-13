# bambu-spike

A test program for one Bambu Lab printer on your network. It connects the way the Layerdeck driver will, and says whether everything the driver needs works on that printer and its firmware. It isn't part of the `layerdeck` release.

It only reads. Nothing reaches the Layerdeck server, and nothing it sends writes or deletes anything on the printer. It sends:

- over MQTT, `pushall` (sent when it connects) and `get_version`, and it subscribes to the printer's report topic;
- over FTPS, `LIST` of `/`, `/cache`, `/data` and `/sdcard` and of the folders those show (one level down, 16 at most), `NLST /`, `SIZE`, `REST` and `RETR`;
- `RETR` of the file it chooses (the smallest of 3 bytes or more, or `--file`), whole and then in ranges, and `RETR` of up to 8 `.3mf` files in ranges, to look for a plate image in each;
- `RETR` of a name that does not exist, to see how the printer refuses it.

With `--clients N` it also opens up to 8 more MQTT connections to see how many the printer accepts.

## Run it

```sh
devbox run -- go build -o build/bambu-spike ./tools/bambu-spike
build/bambu-spike discover                                      # lists the printers on this network and their addresses
read -rs LAYERDECK_ACCESS_CODE; export LAYERDECK_ACCESS_CODE   # the LAN access code; not echoed
build/bambu-spike --serial 01P00A000000000 --clients 2         # finds the printer's address itself
build/bambu-spike --host 192.168.1.50 --serial 01P00A000000000 # or give the address
```

Many printers: run the spike once per printer, each with its own `--serial` and `--out`.

Without `--host` the spike listens for the printer's announcement (SSDP on UDP 2021, as Bambu Studio does) for up to `--discover-seconds` (default 8, at most 60), and connects to the address it announced. It stops listening as soon as that printer is heard. With `--host` it still listens, and the report says whether the printer announced itself and whether at that address; the typed address is used either way. `--no-discover` skips the listening, and then `--host` is required. The listener binds UDP 2021, which Bambu Studio on the same computer may hold: close it, or pass `--host`. Only a private network address is believed, but an announcement is not authenticated: anything on the network can send one, and the access code goes to the address it names. The certificate decides only with `--pin`; without `--host` and `--pin` the spike warns before it connects. Pass `--pin` (the `cert_sha256` from the Python config) or `--host` to be sure.

`discover` prints one line per printer, sorted by serial: serial, address, model and the name its owner gave it. This goes to the terminal only; the name is never written to a report or a capture.

The access code is never accepted as a flag value, so it stays out of `ps` and your shell history.

| Exit | Meaning |
| --- | --- |
| 0 | The gate passed: every gate check passed. |
| 1 | A gate check failed, you pressed Ctrl-C, the printer was not found (no address), or the report could not be written. A Ctrl-C while the spike is still looking for the printer writes nothing. A Ctrl-C after that writes the report, and the output says it is incomplete. |
| 2 | Usage error. |
| 3 | The gate is incomplete: a gate check was skipped, and its line says what it needs. |

`--timeout` (default 60 s) bounds each connection, each answer and each whole download: the library sets one deadline per transfer, so a large file on a slow link needs a larger value. A download that runs out of time says so and names `--timeout`. A second Ctrl-C ends the program at once.

FTPS file checks need a file on the printer's storage. If the spike finds none, use **Send** (not Print) in Bambu Studio, then run it again. If the TLS handshake fails, try `--legacy-ciphers`, and then `GODEBUG=tlsrsakex=1,tls3des=1`.

| Exit of `discover` | Meaning |
| --- | --- |
| 0 | At least one printer was heard. |
| 1 | None was heard, the listener could not start (the output says which), or you pressed Ctrl-C (nothing is listed). |
| 2 | Usage error. |

## Record a filament load

```sh
build/bambu-spike capture --serial 01P00A000000000 --seconds 600 --out loads.json   # --host 192.168.1.50 if it is not found
```

It finds the printer the same way as the spike (`--host`, `--no-discover` and `--discover-seconds` work alike). Start it, then load or swap a spool from the printer's screen. Stopping early (Ctrl-C) discards the recording: the file is written only when the time is up. If the connection to the printer drops, the capture stops with an error and writes nothing. The file is in the Python bridge's capture format, written by the same code as `layerdeck ams --capture`, so `layerdeck ams --replay-loads loads.json` reads it.

| Exit | Meaning |
| --- | --- |
| 0 | The capture was written. |
| 1 | The printer was not found, the connection failed or dropped, you pressed Ctrl-C (at any point; nothing is written), or the file could not be written. |
| 2 | Usage error. |

## What the files hold

The report and the capture are redacted the way the Python bridge redacts a capture:
- the serial, the access code and IP addresses;
- AMS serials, Wi-Fi name, MAC address and user id;
- job names;
- RFID tag ids.

The report also replaces the Bambu cloud ids `model_id`, `design_id` and `project_id` (a model or design id names what you printed), unless they are `0` or empty. The capture keeps them, as Python's does.

The report keeps firmware versions (`sw_ver`, `hw_ver`, `loader_ver`; a version such as `00.00.00.04` would otherwise read as an IP address) and only the first 16 hex digits of each certificate fingerprint. Folder listings appear as counts by file type for each folder path, never as file names (a folder path is the printer firmware's own). Both files are written with mode 0600; read one before you share it.
