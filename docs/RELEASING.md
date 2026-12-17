# Releasing

Commits go straight to `main`; there is no pull-request rule and no
reviewer. `main` cannot be force-pushed or deleted. Pushing a tag is the
release: nobody approves the signing. Six CI checks (`lint`, `test` on
Linux and Windows, `offline`, `snapshot`, `parity`) are required on the
exact commit that is signed, and the signing workflow checks them itself
(`test` on macOS also runs on every push and blocks signing if it has
already failed, without stalling releases on GitHub's macOS runner queue).
Accepted risk: a stolen push credential can ship a signed release; the
owner accepted this (2026-12-02).

1. Push the commit to `main` (you can push the tag right away too:
   `ci.yml` only triggers on `main`, and `publish.yml` waits up to 30
   minutes for all seven required CI checks on that exact commit to pass
   before signing).

2. Tag that commit and push the tag:

       git tag -a v2.0.0-alpha.2 -m "layerdeck 2.0.0-alpha.2"
       git push origin v2.0.0-alpha.2

   While `StableReleases` is false (`internal/release`), every release is a
   pre-release: a tag without a hyphen is
   refused before anything is built. `release.yml` builds the seven
   binaries in parallel across six runners (six `layerdeck` builds and the
   Windows launcher `layerdeck-bg`) with GoReleaser (`--single-target`) and
   attests every binary. It has no secret and no release rights: it cannot
   touch a release.

3. When that run succeeds, `publish.yml` starts by itself (`workflow_run`),
   from `main`'s copy of the workflow. The `release` environment, which
   holds the signing key, admits only `main` and has no reviewer.
   `publish.yml` checks that the run is the tag's `release.yml` push run,
   that the tag names that run's commit and the commit is on `main`, that
   `main` still refuses deletion and force pushes, that the six required CI
   checks passed on that exact commit (and `test (macos-26)` has not failed,
   waiting up to 30 minutes for CI), and that every binary is attested by
   the tag's run on a GitHub-hosted runner. Only
   then does it write `SHA256SUMS`, sign `manifest.json` with the release
   key (the signer is built from `main`), check that the signed version is
   the tag's, create the release and upload every file. It publishes only
   when the release holds exactly the nine files and each one, downloaded
   again, is byte for byte the file it signed.

   To retry, re-run the failed `publish` run (`gh run rerun RUN_ID`), or
   re-run the tag's `release` run to start `publish.yml` again from
   `main`'s current head. A retry finishes the same draft; it never changes
   a published release.

`release.yml` runs on every push, because its `v*` tag filter is not in
the runner guard's YAML subset; its job is skipped unless the ref is a
`v*` tag, and the `publish` run each such run starts is skipped too.

`release/tested` lists the platforms tested on a real machine, one per
line: Linux since 2026-12-13, macOS since 2026-12-17. The
manifest, the release notes and the note near the top of README.md
are built from it (a test keeps the README in step), so a platform is
claimed tested only by a change to that file.

The same commit and Go version build the same bytes: `task release:check`
shows it, and `goreleaser release --clean` on the tag gives a
`build/dist/SHA256SUMS` equal to the release's (GoReleaser never publishes
here, so it needs no token).
