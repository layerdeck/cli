# Test fixtures

Recorded slices, not hand-typed input: the parser is only worth testing
against what the slicers actually write. Each was copied byte for byte from
the test data of the Layerdeck Python client scripts, version 1.6.12
(commit `c31ea6338e32bc1e7688a795a0aab1b73f691404`).
While both implementations exist, a fixture is added there first (the
Python tests read it), then copied here. The `.expected.json` sidecars are
shared: both test suites assert them. A sidecar is written by hand, by a
person reading the G-code; it is the assertion, not the parser's output.

| File | Slicer | SHA-256 |
| --- | --- | --- |
| `bambu_studio_tail.gcode` | Bambu Studio 02.08.02.61, two objects, two filaments | `2ad3d514b9cddd7c7a6199c5cc59c4c3acf16b42ae0db095983fd29187bc575d` |
| `bambu_studio_full_small.gcode` | Bambu Studio 02.09.02.62, a 10 mm cube with a 5 mm cube on top, two filaments | `2274c24570becd801230ccbbeb7556f566a0394f72cd6b13190fcec129848db5` |

`bambu_studio_tail.gcode` is a cut: the whole config block up to
`; CONFIG_BLOCK_END`, then the last 800 lines. `bambu_studio_full_small.gcode`
is the whole file, because the per-layer grams profile needs every layer.
In it slot 0 first extrudes on layer 1 and slot 1 on layer 31.

`orcaslicer_tail.gcode` and `bambu_studio_chain_tail.gcode` (a slice from
two chained AMS units, using a filament at flat index 4 or more) are not
recorded yet; `TestOrcaSlicerTail` and `TestChainFlatSlotNumbering` skip
until each is added beside its sidecar. Never write a home folder, a host
name or a user name in a fixture or in this file: Task 27's privacy scan
fails the release on them.

`preview/*.3mf` are not recordings: `parity/preview.py` makes them from the
frozen bridge's own test shapes, with every member stored and a fixed date,
so the same bytes come out each time. Their goldens are in `golden/preview`.

`ams/*.json` are written by `parity/ams.py` too: the tray writes of
`layerdeck ams --push` (cases built on `bridge/ams2pro_pushall.json`), the
printer replies that refuse one, and captures made from the load cases of
`bridge/` for `--replay-loads`. `ams/redact_in.json` is a hand-made capture
for the redaction (it was the bambu spike's). Their goldens are in
`golden/ams`.
