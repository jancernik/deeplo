## Prerequisites

- **Go**: see `go.mod` for the version.
- **make** and **git**.
- **Docker Engine + Compose v2**: only for the integration tests and the dev environment.

## Setup

```bash
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest
go install github.com/evilmartians/lefthook@latest
lefthook install
```

`lefthook install` wires up two hooks: **pre-commit** (lint, test, build) and
**commit-msg** (Conventional Commits, see below).

## Build and test

```bash
make build             # bin/deeplo (daemon + CLI)
make check             # fmt, vet, and unit tests
make test-unit         # unit tests, no Docker
make test-integration  # integration tests, needs local Docker
make lint              # golangci-lint
```

## Dev environment

`dev/dev up` starts deeplo from this checkout with a git forge and deploy targets,
all in local containers. `make e2e` runs the main deploy flows end to end. See
[Dev environment](https://deeplo.xyz/contributing/dev-environment).

## Commit messages

Commits follow [Conventional Commits](https://www.conventionalcommits.org):
`type(scope): summary`, with an imperative, lowercase summary. The scope is optional
(`engine`, `planner`, `config`, ...); a `!` marks a breaking change (`feat!: drop config v1`).

Types: `feat`, `fix`, `perf`, `refactor`, `docs`, `test`, `build`, `ci`, `chore`.

## Pull requests

- Branch off `main` and keep each PR to a single change.
- Make sure `make check lint` passes. CI runs the same on every PR.

## Releases

Push a `vX.Y.Z` tag on `main`. The release workflow publishes the binaries and the
Docker image, then moves the `website` branch to the tag, which Netlify deploys.

To ship a docs fix before the next release, merge it to `main` first, then
cherry-pick it onto `website`. The next release overwrites `website`.
