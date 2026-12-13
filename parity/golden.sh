#!/bin/sh
# Rewrites testdata/parity, testdata/names, testdata/python, testdata/preview,
# testdata/ams and testdata/golden from the frozen Python references (the hook in
# parity/reference, the AMS bridge in parity/reference/bridge). The goldens
# are what the Go client must produce, byte for byte: <case>.payload.json
# from --dry-run, <case>.flush.txt from --flush, and parity/drivers.py's
# files (<case>.request.json, the body submit POSTs, among them).
#
#     sh parity/golden.sh
set -eu

root="$(cd "$(dirname "$0")/.." && pwd)"
ref="$root/parity/reference/layerdeck_print.py"

python3 -c 'import sys; sys.exit(sys.version_info < (3, 12))' || {
	echo "parity: Python 3.12 or newer is needed; its sum() is the compensated one the Go code copies" >&2
	exit 1
}
(cd "$root/parity/reference" && sha256sum -c --quiet SHA256SUMS)
(cd "$root/parity/reference/bridge" && sha256sum -c --quiet SHA256SUMS)

python3 -I "$root/parity/cases.py" "$root/testdata/parity"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
export LAYERDECK_CONFIG="$tmp/config.json" LAYERDECK_LOG="$tmp/log.txt"
unset SLIC3R_PP_OUTPUT_NAME

rm -rf "$root/testdata/golden"
mkdir -p "$root/testdata/golden"
for f in "$root"/testdata/*.gcode "$root"/testdata/parity/*.gcode; do
	name="$(basename "$f" .gcode)"
	python3 -I "$ref" "$f" --dry-run >"$root/testdata/golden/$name.payload.json" 2>/dev/null
	python3 -I "$ref" "$f" --flush >"$root/testdata/golden/$name.flush.txt"
done
unset LAYERDECK_CONFIG
python3 -I "$root/parity/drivers.py"
python3 -I "$root/parity/bridge.py"
python3 -I "$root/parity/preview.py"
python3 -I "$root/parity/ams.py"
# An empty payload or request would pass for a reference that printed
# nothing: name the case instead.
for f in "$root"/testdata/golden/*.payload.json "$root"/testdata/golden/*.request.json; do
	test -s "$f" || {
		echo "parity: $(basename "$f") is empty: the reference wrote nothing for $(basename "$f" | cut -d. -f1)" >&2
		exit 1
	}
done
echo "goldens: $(ls "$root/testdata/golden" | wc -l) files" >&2
