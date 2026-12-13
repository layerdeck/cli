#!/usr/bin/env bash
# sandbox.sh WORK [--linked] [COMMAND...]
#
# Runs COMMAND (default: bash) as user "me" on a computer that is not
# this one: a private network namespace with only the loopback interface
# (no real printer, no real server can be reached), /home replaced by
# WORK/homedir mounted as /home/me, an empty /run/user, the host name
# "workshop-pc", and stub systemctl and loginctl. Before COMMAND starts, the
# fake printer and server (demo serve) and the daemon (layerdeck run) are
# running. WORK/bin must hold demo and layerdeck; record.sh builds them.
# WORK must not be under /home, which the sandbox replaces.
#
# --linked: the computer is linked, with the printer Bench, its history, a
# print in the outbox, and the background service installed. Without it
# the computer is new, for layerdeck init.
set -euo pipefail

case "${1:-}" in
--as-root)
	shift
	work="$1"
	shift
	ip link set lo up
	# The printer's ports 990 and 8883 and the server's port 80, as any user.
	echo 0 >/proc/sys/net/ipv4/ip_unprivileged_port_start
	hostname workshop-pc
	mount -t tmpfs demo /home
	mkdir /home/me
	mount --bind "$work/homedir" /home/me
	# Whoever runs this is "me" in the sandbox, in every lookup.
	printf 'root:x:0:0::/root:/bin/sh\nme:x:%s:%s:Me:/home/me:/bin/bash\n' "$DEMO_UID" "$DEMO_GID" >"$work/passwd"
	printf 'root:x:0:\nme:x:%s:\n' "$DEMO_GID" >"$work/group"
	mount --bind "$work/passwd" "$(realpath /etc/passwd)"
	mount --bind "$work/group" "$(realpath /etc/group)"
	# nscd would answer user lookups from this computer's own list.
	if [ -d /run/nscd ]; then mount -t tmpfs demo /run/nscd; fi
	mount -t tmpfs -o mode=755 demo /run/user
	mkdir -m 700 "/run/user/$DEMO_UID"
	exec unshare --user --map-user="$DEMO_UID" --map-group="$DEMO_GID" -- "$work/sandbox.sh" --as-user "$work" "$@"
	;;
--as-user)
	shift
	work="$1"
	shift
	linked=""
	if [ "${1:-}" = --linked ]; then
		linked="--linked"
		shift
	fi
	for v in $(env | grep -E '^(XDG_|LAYERDECK_|DBUS_|SSH_|DISPLAY|WAYLAND_|BROWSER)' | cut -d= -f1); do unset "$v"; done
	export HOME=/home/me USER=me LOGNAME=me XDG_RUNTIME_DIR="/run/user/$DEMO_UID" LAYERDECK_DEMO=1 PS1='$ '
	export PATH="$HOME/.local/bin:$work/stubs:$DEMO_PATH"
	cd "$HOME"
	"$work/bin/demo" serve $linked "$work/snapshot.json" >"$work/demo.log" 2>&1 &
	for _ in $(seq 100); do grep -q serving "$work/demo.log" && break; sleep 0.1; done
	grep -q serving "$work/demo.log" || { cat "$work/demo.log" >&2; exit 1; }
	if [ -n "$linked" ]; then
		layerdeck service install >/dev/null
	fi
	layerdeck run >/dev/null 2>&1 &
	for _ in $(seq 100); do layerdeck status --json >/dev/null 2>&1 && break; sleep 0.1; done
	if [ -n "$linked" ]; then
		# Until the daemon follows Bench and has heard its job.
		for _ in $(seq 150); do layerdeck status --json 2>/dev/null | grep -q '"benchy"' && break; sleep 0.2; done
	fi
	if [ $# -eq 0 ]; then
		set -- bash --norc --noprofile
	fi
	exec "$@"
	;;
esac

here="$(cd "$(dirname "$0")" && pwd)"
work="$(mkdir -p "$1" && cd "$1" && pwd)"
shift
case "$work" in
/home | /home/*) echo "sandbox.sh: $work is under /home, which the sandbox replaces; use a folder under /tmp" >&2; exit 1 ;;
esac
for bin in demo layerdeck; do
	[ -x "$work/bin/$bin" ] || { echo "sandbox.sh: $work/bin/$bin is missing; record.sh builds it" >&2; exit 1; }
done
rm -rf "$work/homedir"
mkdir -p "$work/homedir/.local/bin"
cp "$work/bin/layerdeck" "$work/homedir/.local/bin/layerdeck"
# Two slicers for init to find: Bambu Studio without the hook, OrcaSlicer
# with it already.
mkdir -p "$work/homedir/.config/BambuStudio/user/1/process" "$work/homedir/.config/OrcaSlicer/user/default/process"
echo '{"name": "0.20mm Standard", "post_process": []}' >"$work/homedir/.config/BambuStudio/user/1/process/standard.json"
printf '{\n  "name": "0.16mm Optimal",\n  "post_process": [\n    "/home/me/.local/bin/layerdeck"\n  ]\n}\n' \
	>"$work/homedir/.config/OrcaSlicer/user/default/process/optimal.json"
# The sandbox cannot see /home, where this folder may be: it runs copies.
rm -rf "$work/stubs"
cp -r "$here/stubs" "$work/stubs"
cp "$here/../../testdata/bridge/ams2pro_pushall.json" "$work/snapshot.json"
cp "$0" "$work/sandbox.sh"
DEMO_UID="$(id -u)" DEMO_GID="$(id -g)"
# The PATH without folders under /home, which the sandbox hides.
DEMO_PATH="$(printf %s "$PATH" | tr : '\n' | while read -r d; do realpath -q "$d" || true; done | grep -v '^/home/' | paste -sd:)"
export DEMO_UID DEMO_GID DEMO_PATH
exec unshare --user --map-root-user --mount --uts --net --pid --fork --mount-proc -- "$work/sandbox.sh" --as-root "$work" "$@"
