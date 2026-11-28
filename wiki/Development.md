# Development

```sh
make test            # vet and tests on memory and SQLite
make postgres        # Postgres 18 in Docker on 127.0.0.1:55433
make test-postgres   # everything
make lint            # shellcheck, script tests, actionlint
```

The repository tests (`repository_test.go`) and the store suite (`storetest`) run on every store: memory, SQLite with a pool, SQLite with one connection, and Postgres (each test in its own schema). CI fails if the Postgres tests skip.

## Releases

Pull requests go into `main` with a merge commit; titles and commits follow Conventional Commits. A release is made by hand from `main`: in the Actions tab, run **Release** (or `gh workflow run release.yml --ref main`). It tags the next version from the commits since the last tag (`fix:` patch, `feat:` minor, `!` major) on `main`'s head and publishes a GitHub release; without such commits it releases nothing. Apps then use `go get github.com/danielgtmn/ablage@vX.Y.Z`, or `@main` for the latest commit.

A Go version is just a git tag, and the Go module proxy keeps every version it has seen for good: a published version cannot be changed or deleted, only marked as retracted in `go.mod`. So release on purpose, when `main` is in a state worth keeping.

Rules and conventions: [AGENTS.md](https://github.com/danielgtmn/ablage/blob/main/AGENTS.md). Pull requests: [CONTRIBUTING.md](https://github.com/danielgtmn/ablage/blob/main/CONTRIBUTING.md).
