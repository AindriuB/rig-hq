# Release runbook

<!-- Read by /ship. Keep it under 40 lines: commands and checks, no prose. -->

## Version bump
- None: no file carries the version. `release.yml` stamps it from the tag (`-X main.version`, image build-arg `VERSION`).
- Start state: `main` clean, equal to `origin/main`, and its files passed CI: compare them with what the last merged PR's CI tested. That is GitHub's test merge of the PR into `main`, not the PR's head:
  `run=$(gh run list --workflow ci.yml --event pull_request --commit <PR head sha> --status success -L 1 --json databaseId --jq '.[0].databaseId')`
  `tested=$(gh run view "$run" --log | grep -Eo '[0-9a-f]{40}:refs/remotes/pull/<PR number>/merge' | sort -u | cut -d: -f1)`
  `gh api "repos/AindriuB/rig-hq/git/commits/$tested" --jq .tree.sha` and `git rev-parse 'origin/main^{tree}'`
  Same hash: tag now, without waiting for CI on `main`. Different, or either is missing: wait until `ci.yml` is green on `main`'s head.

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
- Relays, before and after a deploy or a relay upgrade: every service is running and its log has no new kind of warning or error. macOS: `launchctl list | grep rig-relay` shows a process id for each (a `--timer` relay has one only while it runs); logs in `~/Library/Logs/rig-relay/*.log`. Linux: `systemctl --user list-units --all 'rig-relay-*'`; logs with `journalctl --user -u 'rig-relay-*'`. Do not rely on `rig-relay status` alone: it can say `not_visible` for a running relay.

## If a step fails
- Do not delete or move a pushed tag. A failed job can be re-run (it updates the draft); otherwise fix forward with `<version+patch>`.
