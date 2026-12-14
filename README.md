# layerdeck

[![ci](https://github.com/layerdeck/cli/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/layerdeck/cli/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/layerdeck/cli?include_prereleases&label=release)](https://github.com/layerdeck/cli/releases)

The [Layerdeck](https://www.layerdeck.net) client for the computer next to
your printers. One file, nothing else to install. It:

- records every slice as a print, with the spools it used;
- follows each Bambu Lab printer on your account: job start and end,
  progress, what every AMS slot holds;
- keeps the AMS in sync with your Layerdeck spools;
- answers the website's **Test** button;
- keeps anything it could not send until the server has it.

![layerdeck status, doctor, ams --dry-run and version -v](docs/media/cli.gif)

> [!NOTE]
> **2.0 is a pre-release.** It replaces the Python scripts
> (`layerdeck.pyz`) and imports their settings on its first run.

Tested on a real machine: Linux. macOS, Windows: checked by CI only, not
yet tested on a real machine. It may not work. Please report what happens.
[Open an issue](https://github.com/layerdeck/cli/issues) for that.

## Install

Download the file for your computer from the
[latest release](https://github.com/layerdeck/cli/releases), check it,
and put it in `~/layerdeck`:

| Computer | File |
|---|---|
| Linux, x86-64 | `layerdeck_linux_amd64` |
| Linux, 64-bit ARM (Raspberry Pi 4 and 5) | `layerdeck_linux_arm64` |
| Linux, 32-bit ARM (Raspberry Pi Zero) | `layerdeck_linux_arm` |
| macOS, Apple silicon | `layerdeck_darwin_arm64` |
| macOS, Intel | `layerdeck_darwin_amd64` |
| Windows | `layerdeck_windows_amd64.exe` and `layerdeck-bg_windows_amd64.exe` |

```sh
cd ~/Downloads
sha256sum -c SHA256SUMS --ignore-missing     # macOS: shasum -a 256 -c SHA256SUMS --ignore-missing
mkdir -p ~/layerdeck
install -m 755 layerdeck_linux_amd64 ~/layerdeck/layerdeck
~/layerdeck/layerdeck verify                 # checks it against the signed manifest
```

On Windows, put both files in one folder as `layerdeck.exe` and
`layerdeck-bg.exe`. The background service needs the second one next to
the first.

## Set up

```sh
~/layerdeck/layerdeck init
```

`init` walks through the whole setup and changes nothing until the last
step:

1. **Account**: links this computer with a code or a QR code.
2. **Printers**: checks each printer on your account (address, access
   code, certificate, LAN-only mode) and gives the fix for a check that
   fails.
3. **Background**: installs the service that keeps the daemon running.
4. **Slicer**: shows the line to add in Bambu Studio, OrcaSlicer or
   PrusaSlicer under *Process → Others → Post-processing scripts*.
5. **Updates**: auto-update on or off, and the channel.
6. **Apply**: shows what will change, then does it.

![layerdeck init](docs/media/init.gif)

`layerdeck init --non-interactive` does the same from flags, for a script;
see `layerdeck init --help`.

## Use

Run `layerdeck` with no arguments in a terminal to open the status
screen. It has five tabs:

- **Overview**
- **Printers**: turn a printer on or off, change its address or access
  code, trust a new certificate, or run its checks again.
- **History**: the last 1000 prints this computer sent or saw.
- **Outbox**: send now, retry, or clear what the server refused.
- **Settings**

A change takes effect at once.

![The status screen](docs/media/status.gif)

| Command | What it does |
|---|---|
| `layerdeck` | The status screen; without a terminal, the overview as text |
| `layerdeck init` | Set this computer up, step by step |
| `layerdeck status [--json]` | What the daemon does, and what is wrong, with the fix |
| `layerdeck doctor [--offline]` | Check the whole setup, changing nothing |
| `layerdeck logs [-n N] [-f]` | The daemon's recent log lines |
| `layerdeck link` / `unlink` | Link this computer, or revoke its token and clear what it saved |
| `layerdeck uninstall [--dry-run] [--yes]` | Remove the client from this computer; see [Remove](#remove) |
| `layerdeck service install \| uninstall \| restart` | Run the daemon in the background as your own user |
| `layerdeck run` | The daemon, in the foreground |
| `layerdeck PATH.gcode` | The slicer hook: record a print |
| `layerdeck print PATH.gcode --dry-run` | Show what would be sent, send nothing |
| `layerdeck outbox` | What waits to be sent |
| `layerdeck printers [--json]` | Printers on this network: LAN-only or cloud, bound or not |
| `layerdeck ams [--serial SN] [--dry-run]` | Sync a printer's AMS trays once, by hand |
| `layerdeck config get [KEY]` / `set KEY VALUE` | Read or change one setting |
| `layerdeck update [--check] [--channel stable\|pre-release] [--plain]` | Install the newest signed release |
| `layerdeck verify` | Check this binary against its signed manifest |
| `layerdeck version [-v] [--short] [--offline] [--json]` | The version, and in a terminal whether a newer release is out on each channel. A pipe or `--short` gets the bare version |

Every command takes `--config FILE` and `--help`.

## How it works

The daemon (`layerdeck run`, normally started by the service):

- **Follows printers.** It follows each Bambu Lab printer on your account
  over MQTT on the local network. It reads each job's plate image and
  filament grams over FTPS (`"ams_preview": false` turns that off).
- **Rereads your account.** Every 5 minutes it rereads your account's
  printers and adds new ones to the config. It never removes one.
- **Finds moved printers.** It listens for printers announcing themselves
  (UDP 2021, as Bambu Studio does). When a printer moves to another
  address, it keeps the new one only once the printer's pinned
  certificate and access code work there.
- **Takes slices from the hook.** It takes each slice from the slicer
  hook through a control socket only your user can open.
- **Keeps what it could not send.** Anything it could not send waits in
  the outbox, on disk, until the server takes it.
- **Shares printers with `layerdeck ams`.** While `ams` uses a printer,
  the daemon stops following it. It picks it up again when `ams` is done,
  or after 5 minutes if `ams` crashed.

The service is a systemd user unit on Linux, a launchd agent on macOS,
and a scheduled task on Windows. The scheduled task starts the daemon
through `layerdeck-bg.exe` and starts it again a minute after a crash. A
unit managed by home-manager, NixOS or nix-darwin is never replaced:
`service install` prints the lines to put in your configuration instead.

**Secrets.** No command shows or logs a token or an access code, and
none takes one as an argument. To supply them, use `link`, `token_file`
or `access_code_file`.

## Configuration

The config is `config.v2.json` in `~/.config/layerdeck` on Linux and
macOS, or in `%LOCALAPPDATA%\Layerdeck` on Windows.
`layerdeck config get` lists every setting. These are the ones you are most likely to change:

| Key | Meaning |
|---|---|
| `server`, `site` | The API and the website; `link` sets both |
| `auto_update` | Install new releases by itself (at most every 6 hours) |
| `update_channel` | `stable` or `pre-release` |
| `ams_preview` | Read plate images and grams over FTPS |
| `crash_reports` | Send a report when a part of the client crashes (on unless you turn it off) |
| `remote_update` | Let the website start an update of this computer (on unless you turn it off) |
| `token_file` | Read the token from a file instead of the config |
| `printers.SERIAL.ip` | A printer's address |
| `printers.SERIAL.access_code_file` | Read a printer's access code from a file |

A read-only config (from Nix, for example) is never written to. The
command that would change it prints the line to add instead.

## What the client sends

Besides your prints, jobs and spools, the client tells the server two
things about itself.

**Health, always.** The daemon reports when it starts, when something
changes (at most every 30 seconds), and every 15 minutes. A report holds
this version, the problems `layerdeck status` shows (by code, such as
`outbox_full`), and each part of the daemon: its kind (`listener`,
`outbox`, `printer`), the printer's id on the website, whether it runs,
and how often it was started again. Never a message, a path, a host name,
a serial or an address. A server too old to take it (HTTP 404) gets none
until the daemon starts again.

A report also holds these settings, so the website can show them:
`auto_update`, `update_channel`, `crash_reports`, `remote_update`, the
kind of background service that runs the daemon (`systemd-user`,
`launchd`, `schtasks`, `none` or `other`) and whether Layerdeck installed
it or it is managed from outside, and how many printers the daemon
follows. And the state of the last update: `checking`, `downloading`,
`installing`, `restarting`, `done`, `failed`, `refused` or `up_to_date`,
the versions it went from and to, the website's request id when the
website started it, and a reason code when it failed (such as
`signature_mismatch`), never the error text. A report goes at once each
time that state changes.

**Crash reports, unless you turn them off.** `crash_reports` is on until
you turn it off in `layerdeck init` (or `layerdeck init --no-crash-reports`),
on the status screen's Settings tab, or with
`layerdeck config set crash_reports false`. When a part of the
client or a command crashes, the report holds this version, the system
(Linux, macOS or Windows, and the processor), which part crashed, the Go
error text for a runtime error (such as `index out of range`), and the
function names with line numbers, with file names relative to the source.
Never a token, an access code, a path on your computer, a serial or what
a file holds. At most 20 a day, the same crash at most once an hour. A
crash while offline waits in the state folder and goes out later; turning
the setting off drops what waits.

`layerdeck status`, `layerdeck doctor` and the Overview show both in one
line:

```
● Reports   health OK, crash reports on
```

## Updates

`layerdeck update`:

1. Reads the channel's `manifest.json` from the website. The manifest is
   signed with the release key pinned in the binary.
2. Downloads the binary from GitHub Releases and checks its SHA-256
   against the manifest.
3. Swaps the binary in and restarts a daemon that runs it. It waits until
   nothing is being sent, for at most 2 minutes.

A binary from the Nix store or Homebrew, or one you cannot write, is
never replaced; `update` says how to update it there instead.

In a terminal each step is shown as it happens (a spinner, and a bar with
the bytes, speed and time left for the download) and ends as one line:

```
✓ Found 2.0.0-alpha.4 on the pre-release channel
✓ Downloaded 11.7 MB in 3s
✓ Checked the signature and the checksum
✓ Replaced 2.0.0-alpha.3 with 2.0.0-alpha.4
✓ Restarted the background service, now 2.0.0-alpha.4
```

A pipe, `--plain`, `NO_COLOR`, `TERM=dumb` or `CI` gets plain lines with
no animation. On Linux and macOS the daemon starts again in the same
process, so `systemctl --user status layerdeck` keeps its old start time;
`layerdeck status` shows the version it runs. When the daemon still runs
an older version than the binary on disk (it was replaced by hand or by
the install script), `status` and `doctor` say so, with the fix.

With `"auto_update": true` the daemon does the same by itself. It looks
at most every 6 hours. When the website sees a newer release on your
channel, it tells a connected daemon, which then looks within a random
0 to 10 minutes instead of waiting for its next look. That message is
only a hint: the daemon still reads and checks the signed manifest, and
installs only what it names.

The website can also start an update of a connected computer (its
Update button). The daemon then runs the same install as
`layerdeck update` at once, the newest signed release of its own
channel, and restarts. The website never names a version, an address or
a command. Turn this off with `layerdeck config set remote_update false`
(or on the Settings tab, or in `layerdeck init`); a request then gets
`refused`. The Updates line says when the website started one:

```
● Updates    auto-update on, pre-release channel
             Update started from the website at 16:02, now 2.0.0-alpha.6
```

The status screen's Overview, `layerdeck status`, `layerdeck doctor` and
`layerdeck update --check` show the newest release of each channel, the
one you follow first:

```
● Updates    auto-update on, pre-release channel
             pre-release  2.0.0-alpha.3 available, installs within 6h 10m
             stable       none published yet
```

They read the same signed manifests as `update`. The screen asks when it
opens and then every 5 minutes; `status` asks when its last look is 5
minutes old. When the website cannot be reached, the line keeps the last
answer and says when it was read. Switch channels with
`layerdeck config set update_channel stable` (or `pre-release`).

On Windows, the running files are renamed to `.old` and removed at the
next start.

## Remove

```sh
layerdeck uninstall --dry-run   # list what it removes
layerdeck uninstall             # list it, ask, then remove it
```

`uninstall` stops and removes the background service, then deletes the
config folder (the token and the printers' access codes), the state folder
(saved items and the local history), and the binary: the whole install
folder when the installer made it (`~/layerdeck`, or
`%LOCALAPPDATA%\Layerdeck` on Windows), else the binary file only. On
Linux and macOS it also removes `~/.local/bin/layerdeck` when that is a
link to this binary, and on macOS the service's log. On Windows it takes
the install folder out of your `PATH`. Without a terminal it needs
`--yes`.

Windows cannot delete a running program: a hidden PowerShell deletes the
binary and its folder right after `uninstall` ends. If it could not start,
`uninstall` prints the line to run.

A binary from Nix, Homebrew or a folder you cannot write stays; remove it
the way you installed it. `uninstall` does not revoke the token: revoke it
on the website, on the Scripts page, or run `layerdeck unlink` first.

## Windows

The commands Layerdeck prints are written for cmd.exe. In PowerShell, put
`& ` before a quoted path:

```powershell
& "C:\Users\Jane Doe\layerdeck\layerdeck.exe" link
```

## Check a download

```sh
sha256sum -c SHA256SUMS --ignore-missing
gh attestation verify layerdeck_linux_amd64 --repo layerdeck/cli
```

`layerdeck verify` also checks the running binary against the release's
signed `manifest.json`.

## Development

```sh
devbox run -- task build
devbox run -- task test
devbox run -- task lint
```

- **README recordings:** `task demo:record` records the GIFs above in a
  sandbox with a fake printer and a fake server. Every name, serial and
  address in them is made up; see [`tools/demo`](tools/demo).
- **Releases:** see [docs/RELEASING.md](docs/RELEASING.md).
