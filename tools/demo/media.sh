#!/usr/bin/env bash
# media.sh REC DOCS WEB
#
# Turns record.sh's recordings in REC into the README's files in DOCS (one
# GIF per desktop recording, and the stills it shows) and the website's in
# WEB (MP4 and WebM of each recording, a poster for each, every still).
# Needs ffmpeg and gifsicle.
set -euo pipefail

rec="$(cd "$1" && pwd)"
docs="$(mkdir -p "$2" && cd "$2" && pwd)"
web="$(mkdir -p "$3" && cd "$3" && pwd)"

# How much faster each recording plays: init waits for the link and for
# the daemon's Test answer.
speed() { if [ "$1" = init ]; then echo 1.5; else echo 1; fi; }

# The frame each recording's poster is.
poster() {
	case "$1" in
	cli) echo cli-doctor ;;
	status) echo status-printer ;;
	init) echo init-failing-check ;;
	esac
}

for size in desktop phone; do
	for mp4 in "$rec/$size"/*.mp4; do
		name="$(basename "$mp4" .mp4)"
		s="$(speed "$name")"
		out="$name-$size"
		[ "$name" = cli ] && out=cli
		filter="setpts=PTS/$s,fps=15"
		ffmpeg -loglevel error -y -i "$mp4" -an -vf "$filter" -c:v libx264 -preset slow -crf 23 -tune animation \
			-pix_fmt yuv420p -movflags +faststart "$web/$out.mp4"
		ffmpeg -loglevel error -y -i "$mp4" -an -vf "$filter" -c:v libvpx-vp9 -crf 33 -b:v 0 -row-mt 1 \
			-deadline good -cpu-used 2 "$web/$out.webm"
		cp "$rec/$size/$(poster "$name").png" "$web/$out-poster.png"
		for png in "$rec/$size"/*.png; do
			cp "$png" "$web/$(basename "$png" .png)-$size.png"
		done
		if [ "$size" = desktop ]; then
			ffmpeg -loglevel error -y -i "$mp4" -vf \
				"setpts=PTS/$s,fps=10,scale=1080:-1:flags=lanczos,split[a][b];[a]palettegen=max_colors=64:stats_mode=diff[p];[b][p]paletteuse=dither=none:diff_mode=rectangle" \
				"$docs/$name.gif"
			gifsicle -O3 --lossy=20 --batch "$docs/$name.gif"
		fi
	done
done

# The README's stills.
for still in cli-doctor status-printer status-history init-link-code init-failing-check init-applied; do
	cp "$rec/desktop/$still.png" "$docs/$still.png"
done
