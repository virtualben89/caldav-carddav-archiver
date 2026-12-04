# Contributing

## Dev setup

Requirements: Go (version in `go.mod`), Docker, optionally `golangci-lint` v2.

```sh
make test    # go test -race
make lint    # golangci-lint
make vuln    # govulncheck
make build   # bin/archiver
make run     # archiver serve on :8080
make docker  # local image
```

Rules for code are in [CLAUDE.md](CLAUDE.md) (they apply to humans too).

## Commits and PRs

- [Conventional Commits](https://www.conventionalcommits.org/) are **required**: `feat:`, `fix:`, `docs:`, `chore:`, `ci:`, `refactor:`, `test:`; `!` or `BREAKING CHANGE:` for breaking changes.
- PRs are **squash-merged**; the PR title becomes the commit message, so it must be a valid Conventional Commit.

## Release flow

Releases are automated with [release-please](https://github.com/googleapis/release-please-action) (`.github/workflows/release-please.yml`).

1. Merges to `main` update a release PR (changelog + version).
2. Merging the release PR creates the tag and GitHub release, and the same workflow then builds and pushes the multi-arch image to `ghcr.io/virtualben89/caldav-carddav-archiver` (tags `X.Y.Z`, `X.Y`, `latest`) with SBOM, provenance and a keyless cosign signature. The publish job lives in this workflow because releases created with `GITHUB_TOKEN` do not trigger other workflows.

Versioning before 1.0: `feat` bumps minor, `fix` bumps patch, breaking changes bump minor.

**First release is 0.1.0**: `release-please-config.json` sets `initial-version: 0.1.0` and the manifest is empty, so the first release PR proposes 0.1.0 regardless of commit types. Afterwards the manifest holds the released version (`feat` -> 0.2.0, `fix` -> 0.1.1). If the first PR ever shows a different version, add `"release-as": "0.1.0"` to the package config for that one release and remove it again afterwards.

Repository setting required: Settings -> Actions -> General -> "Allow GitHub Actions to create and approve pull requests".
