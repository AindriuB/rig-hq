# Release runbook

<!-- Read by /ship. Keep it under 30 lines: commands and checks, no prose. -->

## Version bump
- None: no file carries the version. `release.yml` stamps it from the tag (`-X main.version`, image build-arg `VERSION`).
- Start state: `main` clean, equal to `origin/main`, `ci.yml` green on its head.

## Tag
- `git tag -a v<version> -m "rig-hq <version>"` on `origin/main`'s head, then `git push origin v<version>` (the tag push is not blocked by main's PR rule).

## Publish targets
| Target | Triggered by | Workflow | Secret it needs |
|---|---|---|---|
| GitHub release (draft: 10 binaries, SHA256SUMS, SHA256SUMS.sigstore.json) | tag push | `release.yml` (`release` job) | none (`GITHUB_TOKEN`, OIDC) |
| ghcr.io/aindriub/rig-hq:`<version>`, `:<major>.<minor>`, `:latest` (cosign-signed) | tag push | `release.yml` (`image` job) | none (`GITHUB_TOKEN`, OIDC) |
| GitHub release published | Andrew, by hand | — | — |
| [rig-skill](https://github.com/AindriuB/rig-skill) updated, on every release | by hand once the GitHub release is published: its README "Maintain" steps, by PR; done when `KNOWN_HQ` in `skills/rig/scripts/lib.sh` on its `main` is `<version>` | — | — |

## Verify the published state
- Release: `gh release view v<version> --json isDraft,assets` lists 12 assets; after Andrew publishes, `isDraft` is false.
- Checksums + signature: download the assets, `sha256sum -c SHA256SUMS`, then `cosign verify-blob` as in README "Install / releases" (cosign via `docker run ghcr.io/sigstore/cosign/cosign:v2.5.2`).
- Image: `docker manifest inspect ghcr.io/aindriub/rig-hq:<version>` shows linux/amd64 and linux/arm64; `cosign verify` as in the README; `:latest` and `:<major>.<minor>` resolve to the same digest.
- Version: `docker run --rm ghcr.io/aindriub/rig-hq:<version> version` (or `/healthz` on a deployed node) reports `<version>`.

## After
- `/aar <version>` once the release is published (x.y.0 only).
- Upgrade rig.local (homelab righq stack): dump the DB first, rebuild/pull, restart; run `rig-hq admin reproject` only if the release notes say so.

## If a step fails
- Do not delete or move a pushed tag. A failed job can be re-run (it updates the draft); otherwise fix forward with `<version+patch>`.
