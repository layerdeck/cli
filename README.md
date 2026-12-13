# layerdeck

The Layerdeck client: one file that records each slice as a print on
Layerdeck, keeps it safe until the server has it, links this computer to
your account, and answers the website's Test button. It is the Go version of
the Python scripts Layerdeck serves at /downloads, and speaks the same
protocol.

This is a preview. Releases tagged `v2.0.0-alpha.N` are not yet what
Layerdeck installs. Keep using `layerdeck.pyz` from your Layerdeck site.
On its first run the binary copies the pyz's settings into
`config.v2.json` and leaves the pyz's `config.json` as it was.

## What it looks like

Recorded with a fake printer and a fake server (`tools/demo`), so every
name, serial and address in them is made up.

![layerdeck status, doctor, ams --dry-run and version -v on a linked computer whose printer is printing](docs/media/cli.gif)

`layerdeck status` and `layerdeck doctor` say what runs and what is wrong;
`layerdeck ams --dry-run` shows what each AMS tray holds.

![The status screen: the overview, a printer's page with what each AMS slot holds, the history, the outbox and the settings](docs/media/status.gif)

`layerdeck` in a terminal opens the status screen: one tab each for the
overview, printers, history, outbox and settings.

![layerdeck init: linking with a code and a QR code, checking two printers where one fails with its fix, then the background service, the slicer hook, updates, the summary and apply](docs/media/init.gif)

`layerdeck init` links the computer, checks each printer and says the fix
for a check that fails, then installs the service and applies it all.

## Commands

    layerdeck                       # the status and settings screen, in a terminal
    layerdeck PATH.gcode            # the slicer hook
    layerdeck print PATH.gcode --dry-run
    layerdeck link
    layerdeck unlink                # revoke the token, clear what this computer saved
    layerdeck run                   # the daemon, in the foreground
    layerdeck status [--json]
    layerdeck doctor [--offline]
    layerdeck service install [--linger] [--no-start] | uninstall | restart
    layerdeck listen
    layerdeck outbox
    layerdeck printers [--seconds N] [--json]   # LAN-only or cloud, bound or not
    layerdeck ams [--serial SN] [--dry-run]     # sync a printer's AMS trays once
    layerdeck update [--channel stable|pre-release] [--check] [--to VERSION] [--allow-downgrade]
    layerdeck verify                # this binary against its signed manifest
    layerdeck logs [-n N] [-f]      # the daemon's recent log lines
    layerdeck config get [KEY] | set KEY VALUE   # one setting; see config --help
    layerdeck version

`layerdeck run` is the background daemon: it answers the website's Test
button, sends saved items, follows each Bambu Lab printer of your account
that the config lists (each job's start and end, its progress, what
every AMS slot holds, each filament load from the printer's screen
outside a print, and the printer's firmware version), and takes each
slice from the hook through a
control socket only your user can open. It never shows or logs a
printer's access code. It also reads each job's plate image and the grams
of filament it uses from the printer over FTPS, and sends them after the
job's start; `"ams_preview": false` in the config turns that off. This is
not tried on a printer yet: the one we have, a P2S, shows no file over FTPS.
Every 5 minutes it rereads your account's printers and writes each one's
Layerdeck id, name and address into the config (a new printer gets a new
entry; nothing is removed), then follows only those. A read-only config is
never written: the daemon logs once which lines to add.
`layerdeck service install` runs it
in the background as your own user: a systemd user unit, a launchd agent,
or a scheduled task that starts it through `layerdeck-bg.exe`, which must
sit next to `layerdeck.exe` and starts it again a minute after a crash. A
unit that home-manager, NixOS or nix-darwin manages (a link into the Nix
store, `/etc/systemd/user`, `/Library/LaunchAgents`) is never replaced;
install prints the lines to put in it. Run it as yourself, not with sudo. `layerdeck status`
says what it does and what is wrong, with the fix; `layerdeck doctor`
checks the whole setup and changes nothing. Neither ever shows a token.
`layerdeck logs` prints the daemon's last lines (it keeps 1000 in memory);
with no daemon running it names the log file and the service's log.
`layerdeck config get` lists the settings and `config set KEY VALUE`
changes one (`server`, `site`, `auto_update`, `update_channel`,
`ams_preview`, `token_file`, and `printers.SERIAL.ip` and the like). A
token or an access code is never given on the command line: use `link`,
`token_file` or `access_code_file`. A read-only config is left alone; set
prints the line to put in it. `layerdeck unlink` revokes this computer's
token on the server, removes it from the config (or the `token_file`),
and clears the state folder: the saved items, the local history and the
learned printer addresses. When the server cannot be reached it still
unlinks here, and says the token stays valid on the server until you
revoke it on the website (Workshop, Scripts).

`layerdeck` with no command, in a terminal, is the status and settings
screen, with five tabs. Overview is what `status` says, with each
printer's job. Printers has each printer's state, job and slots; on a
printer's page you turn its watcher on or off (`"enabled": false`), change
its address or access code, trust a changed certificate, or run the
checks. History has the prints this computer sent or saw (the hook and
the daemon keep the last 1000 in `history.jsonl` in the state folder; a
server change clears it), and the address of the full history on the
website. Outbox has what waits and what the server refused: send all now,
retry one, or clear the refused. Settings has the server, linking, the
background service, auto-update and its channel, and plate previews. A
change is saved in the config and the daemon uses it at once; with a
read-only config the screen shows the line to put in it instead. With no
terminal, `layerdeck` prints the overview as `status` does.

`layerdeck ams` is the Python bridge's `ams`, run by hand: it reads what
each AMS slot of a printer holds and syncs it to Layerdeck once, for
`--serial SN` or every printer in the config. Its options keep the Python
names: `--printer-ip`, `--printer-id` and `--ams-model` (saved, with
`--serial`), `--trust-new-cert SHA256`, `--repin` and `--ca-file` (trust a
printer's certificate; at a terminal it asks), `--ask` (pick the spool of a
tray Layerdeck cannot identify), `--push` and `--push-k` (write a chosen
spool's filament to an idle tray without an RFID tag), `--from-file` and
`--dry-run`, `--capture FILE` with `--capture-seconds N` (record a redacted
report to share), `--replay-loads FILE`, and `--preview-test OUT.png` with
`--preview-path PATH` (read a job's plate image over FTPS). `--watch` and
`--all` are gone: the daemon does that. While `ams` uses a printer, a
running daemon stops following it (`status` shows it as paused) and starts
again when `ams` is done. An `ams` that crashed holds the printer no longer
than its pause: 5 minutes, or a capture's length and 30 s.

The daemon also listens for printers announcing themselves on the local
network (UDP 2021, as Bambu Studio does), and finds a printer that moved
to another address. It keeps that address, in the state folder and never
in the config, only once the printer's pinned certificate and its access
code work there, and tries it first until it stops answering.

Tested on a real machine: Linux. macOS, Windows: checked by CI only, not
yet tested on a real machine. It may not work; please report what happens.

`layerdeck update` installs the newest release of its channel
(`pre-release` for a pre-release, else `stable`; `--channel` saves
`update_channel` in the config, except with `--check`, which changes
nothing). The website serves each channel's
`manifest.json`, signed with the release key this binary pins; the binary
itself comes from GitHub Releases over https, from GitHub's release hosts
only, and must match the manifest's SHA-256. A running daemon that runs
this binary then starts again with it, once no print event waits in its
memory and the outbox is not sending (at most 2 minutes), and update waits
until it reports the new version. A daemon that runs another binary is
left alone: update names that binary. A binary in the Nix store, from Homebrew, or one you cannot
write is never replaced: update says how to update it there. The website
is the config's `site`, which `link` saves; with the public server it is
`https://www.layerdeck.net`. On Windows the running `layerdeck.exe` and
`layerdeck-bg.exe` are renamed to `.old` (or `.old-2` and so on, while an
older one is still in use) and removed at the daemon's next start; the
launcher hands over to the new `layerdeck-bg.exe` when the daemon restarts. With `"auto_update": true` in the config the daemon does the same by
itself: it looks at most every 6 hours, installs a newer release once no
print event waits in its memory and the outbox is not sending, and starts
again with it once that is still so after the download; one that fails is a problem in `status`, tried again 6 hours
later. `status --json` shows what the last look found, under `update`,
with the platforms the release was tested on. `layerdeck verify` checks
the running binary's SHA-256 against the signed manifest of its own
version; once its channel serves a newer one, it says so.

On Windows, the commands Layerdeck prints are written for cmd.exe. In
PowerShell, if the path to `layerdeck.exe` has a space in it, type `& `
before the quoted path, for example
`& "C:\Users\Jane Doe\layerdeck\layerdeck.exe" link`.

Check a download:

    sha256sum -c SHA256SUMS --ignore-missing
    gh attestation verify layerdeck_linux_amd64 --repo layerdeck/cli

Build: `devbox run -- task build`. Test: `devbox run -- task test`.

## Releasing

Commits go straight to `main`; there is no pull-request rule and no
reviewer. `main` cannot be force-pushed or deleted. Pushing a tag is the
release: nobody approves the signing. The seven CI checks (`lint`, `test`
on three systems, `offline`, `snapshot`, `parity`) are required on the
exact commit that is signed, and the signing workflow checks them itself.
Accepted risk: a stolen push credential can ship a signed release; the
owner accepted this (2026-12-02).

1. Push the commit to `main` and wait for CI to pass on it (a run that a
   newer push cancelled does not count).

2. Tag that commit and push the tag:

       git tag -a v2.0.0-alpha.2 -m "layerdeck 2.0.0-alpha.2"
       git push origin v2.0.0-alpha.2

   Until phase 4 every release is a pre-release: a tag without a hyphen is
   refused before anything is built. `release.yml` tests, builds the seven
   binaries (six `layerdeck` builds and the Windows launcher
   `layerdeck-bg`), `SHA256SUMS` and the changelog with GoReleaser, and attests
   them. It has no secret and no release rights: it cannot touch a release.

3. When that run succeeds, `publish.yml` starts by itself (`workflow_run`),
   from `main`'s copy of the workflow. The `release` environment, which
   holds the signing key, admits only `main` and has no reviewer.
   `publish.yml` checks that the run is the tag's `release.yml` push run,
   that the tag names that run's commit and the commit is on `main`, that
   `main` still refuses deletion and force pushes, that the seven CI checks
   passed on that exact commit (it waits up to 30 minutes for CI), and that
   every file is attested by the tag's run on a GitHub-hosted runner and
   matches `SHA256SUMS`. Only then does it sign `manifest.json` with the
   release key (the signer is built from `main`), check that the signed
   version is the tag's, create the release and upload every file. It
   publishes only when the release holds exactly the nine files and each
   one, downloaded again, is byte for byte the file it signed.

   To retry, re-run the failed `publish` run (`gh run rerun RUN_ID`), or
   re-run the tag's `release` run to start `publish.yml` again from
   `main`'s current head. A retry finishes the same draft; it never changes
   a published release.

`release.yml` runs on every push, because its `v*` tag filter is not in
the runner guard's YAML subset; its job is skipped unless the ref is a
`v*` tag, and the `publish` run each such run starts is skipped too.

`release/tested` lists the platforms tested on a real machine, one per
line: Linux since 2026-12-13. The
manifest, the release notes and the sentence near the top of this README
are built from it (a test keeps the README in step), so a platform is
claimed tested only by a change to that file.

The same commit and Go version build the same bytes: `task release:check`
shows it, and `goreleaser release --clean` on the tag gives a
`build/dist/SHA256SUMS` equal to the release's (GoReleaser never publishes
here, so it needs no token).
