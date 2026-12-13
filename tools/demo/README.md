# tools/demo

Records the README's GIFs (`docs/media/`) and the website's videos, from
this build, on a computer that is not yours:

    task demo:record                  # docs/media/ and build/demo/web/
    VERSION=2.0.0-alpha.2 task demo:record

It needs `vhs`, `ffmpeg` and `gifsicle` on the PATH (for example
`devbox global add vhs ffmpeg gifsicle`), and Linux with unprivileged user
namespaces.

- `sandbox.sh` runs a shell as user `me` in its own network namespace (only
  the loopback interface), with `/home` replaced by an empty home, stub
  `systemctl` and `loginctl`, and the host name `workshop-pc`. Your
  config, daemon, printers and the real server cannot be reached from it.
- `main.go` (`demo serve`) is the fake world inside it: the fake Bambu Lab
  printer from `bambu-mqtt/bambutest` on 127.0.0.1 ports 8883 and 990, and
  a fake Layerdeck server on http://127.0.0.1 for `maker@example.com`,
  workspace Workshop. It refuses to start outside the sandbox.
- `record.sh` builds `layerdeck` and the demo and plays each tape in
  `tapes/` with vhs, at 1440x900 and 390x844 (the CLI tour at 1440x900
  only).
- `media.sh` turns the recordings into GIFs and stills for `docs/media/`,
  and MP4, WebM, posters and every still for the website.

Look at every still before committing: nothing personal may show.
