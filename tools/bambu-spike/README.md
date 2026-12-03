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
read -rs LAYERDECK_ACCESS_CODE; export LAYERDECK_ACCESS_CODE   # the LAN access code; not echoed
build/bambu-spike --host 192.168.1.50 --serial 01P00A000000000 --clients 2
```

The access code is never accepted as a flag value, so it stays out of `ps` and your shell history.

| Exit | Meaning |
| --- | --- |
| 0 | The gate passed: every gate check passed. |
| 1 | A gate check failed, you pressed Ctrl-C (the report is written, and the output says it is incomplete), or the report could not be written. |
| 2 | Usage error. |
| 3 | The gate is incomplete: a gate check was skipped, and its line says what it needs. |

`--timeout` (default 60 s) bounds each connection, each answer and each whole download: the library sets one deadline per transfer, so a large file on a slow link needs a larger value. A download that runs out of time says so and names `--timeout`. A second Ctrl-C ends the program at once.

FTPS file checks need a file on the printer's storage. If the spike finds none, use **Send** (not Print) in Bambu Studio, then run it again. If the TLS handshake fails, try `--legacy-ciphers`, and then `GODEBUG=tlsrsakex=1,tls3des=1`.

## Record a filament load

```sh
build/bambu-spike capture --host 192.168.1.50 --serial 01P00A000000000 --seconds 600 --out loads.json
```

Start it, then load or swap a spool from the printer's screen. Stopping early (Ctrl-C) discards the recording: the file is written only when the time is up. If the connection to the printer drops, the capture stops with an error and writes nothing. The file is in the Python bridge's capture format, so `layerdeck.pyz ams --replay-loads loads.json` reads it.

| Exit | Meaning |
| --- | --- |
| 0 | The capture was written. |
| 1 | The connection failed or dropped, you pressed Ctrl-C, or the file could not be written. |
| 2 | Usage error. |

## What the files hold

The report and the capture are redacted the way the Python bridge redacts a capture:
- the serial, the access code and IP addresses;
- AMS serials, Wi-Fi name, MAC address and user id;
- job names;
- RFID tag ids.

The report keeps firmware versions (`sw_ver`, `hw_ver`) and only the first 16 hex digits of each certificate fingerprint. Folder listings appear as counts by file type for each folder path, never as file names (a folder path is the printer firmware's own). Both files are written with mode 0600; read one before you share it.
