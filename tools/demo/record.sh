#!/usr/bin/env bash
# record.sh OUT [TAPE...]
#
# Builds layerdeck and the demo, then records each tape in tapes/ (default:
# all) with vhs in the sandbox (see sandbox.sh): OUT/desktop/NAME.mp4 at
# 1440x900 and OUT/phone/NAME.mp4 at 390x844 (not cli), with the tape's screenshots
# next to them. media.sh turns these into the README's GIFs and the
# website's files. VERSION (default: git describe) is the version shown.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
out="$(mkdir -p "$1" && cd "$1" && pwd)"
shift
tapes=("$@")
if [ ${#tapes[@]} -eq 0 ]; then
	tapes=(cli status init)
fi

work="$(mktemp -d /tmp/layerdeck-demo.XXXXXX)"
[ -n "${DEMO_KEEP:-}" ] || trap 'rm -rf "$work"' EXIT
mkdir -p "$work/sandbox/bin"
commit="$(git -C "$root" rev-parse HEAD)"
date="$(TZ=UTC git -C "$root" log -1 --date=format-local:%Y-%m-%dT%H:%M:%SZ --format=%cd)"
pkg=github.com/layerdeck/cli/internal/version
# The version the build shows: VERSION, else what git describe says.
version="${VERSION:-$(git -C "$root" describe --tags --always | sed "s/^v//")}"
(
	cd "$root"
	CGO_ENABLED=0 go build -tags "netgo osusergo" -trimpath \
		-ldflags "-s -w -X $pkg.Version=$version -X $pkg.Commit=$commit -X $pkg.Date=$date" \
		-o "$work/sandbox/bin/layerdeck" ./cmd/layerdeck
	go build -o "$work/sandbox/bin/demo" ./tools/demo
)

# size NAME WIDTH HEIGHT FONTSIZE PADDING
size() {
	mkdir -p "$out/$1"
	for tape in "${tapes[@]}"; do
		# The CLI's plain output wraps badly at phone width: desktop only.
		[ "$1" = phone ] && [ "$tape" = cli ] && continue
		linked="--linked"
		[ "$tape" = init ] && linked=""
		{
			echo "Output $tape.mp4"
			echo "Set Shell bash"
			echo "Set Width $2"
			echo "Set Height $3"
			echo "Set FontSize $4"
			echo "Set Padding $5"
			echo "Set Framerate 30"
			echo "Set TypingSpeed 45ms"
			echo "Set Theme \"Catppuccin Mocha\""
			echo "Hide"
			echo "Type \"exec $here/sandbox.sh $work/sandbox $linked\""
			echo "Enter"
			echo "Wait+Screen@90s /(?m)^\\$/"
			echo "Type \"clear\""
			echo "Enter"
			echo "Sleep 500ms"
			echo "Show"
			cat "$here/tapes/$tape.tape"
		} >"$work/$1-$tape.tape"
		(cd "$out/$1" && vhs "$work/$1-$tape.tape")
	done
}

size desktop 1440 900 20 24
size phone 390 844 14 8
