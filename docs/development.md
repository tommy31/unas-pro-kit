# Developing unas-kitd

## Purpose

`unas-kitd` is the service of the kit on the NAS. It serves the iSCSI API that the Drive pages call, and the volume API of the Kubernetes CSI driver. This page tells how its code is laid out, and how to check and build a change.

The sources are in [platform/server](../platform/server). It is one Go module, `github.com/tommy31/unas-pro-kit/platform/server`, with one command.

## Layout

| Path | Holds |
|---|---|
| `cmd/unas-kitd` | the flags, `-check`, `-validate`, `-version`, `-update`, the signals |
| `internal/config` | the settings and their validation |
| `internal/server` | the wiring: every subject built once, the two HTTP servers, the background work |
| `internal/hostgroup`, `internal/lun`, `internal/snapshot`, `internal/backup`, `internal/space` | one subject each: its rules and its routes |
| `internal/csi` | the volume API of the CSI driver |
| `internal/dashboard`, `internal/throughput` | the iSCSI figures of the dashboard of Drive |
| `internal/s3` | the S3 page |
| `internal/health` | the health check of the kit |
| `internal/release` | the release installed and the latest one published |
| `internal/update` | the update to a published release: download, signature, unpacking, installation and the way back. Run by `unas-kit-update.service`, not by the service |
| `internal/unifi` | the alarms and push notifications of UniFi OS |
| `internal/drivelog` | the System Logs of Drive: what a change did to LIO, as rows of the database of Drive |
| `internal/lio` | reads of LIO in configfs, changes through the rtslib helper, the lock every change takes |
| `internal/storage` | btrfs: reflink, extents, free space, atomic writes |
| `internal/web` | what every route shares: the checks of the caller, the JSON answers, the refusals |
| `internal/periodic` | the loops of the background work |
| `internal/testkit`, `internal/unifi/unifitest` | fakes shared by the tests |

A subject package follows one pattern:

- `service.go` holds a `Service` struct with exported dependency fields and typed methods. It knows nothing of HTTP.
- `handler.go` holds a `Handler` that decodes the request, calls the service and writes the JSON. `ReadRoutes` and `WriteRoutes` register its routes.
- A dependency is an interface declared by the package that uses it, with the few methods it needs.
- The tests mount the handler alone on a mux, over the fake LIO tree of `testkit`.

`internal/backup` and `internal/csi` do not follow the pattern yet: their methods still have the HTTP shape.

## Usage

The code needs Linux and Go 1.26. On another system, run the targets in a container, from `platform/server`:

```bash
docker run --rm -v "$PWD:/src" -w /src golang:1.26 make test
```

`make lint` needs `golangci-lint` v2 built with the Go version of `go.mod`:

```bash
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
```

## Parameters

| Target | Does |
|---|---|
| `make check` | everything the CI runs: the targets below, in order |
| `make fmt` | fails when a file is not formatted with `gofmt` |
| `make vet` | `go vet` |
| `make lint` | `golangci-lint` with [.golangci.yml](../platform/server/.golangci.yml) |
| `make test` | the tests with the race detector |
| `make cover` | the tests, then fails under 85 % of coverage over all packages |
| `make build` | the arm64 binary of the NAS, `unas-kitd`; `VERSION=v0.3.0 make build` sets what `-version` prints |
| `make tidy` | fails when `go.mod` or `go.sum` would change |
| `make vuln` | `govulncheck` on the reachable code |

## Examples

Check a change before a pull request:

```bash
cd platform/server
docker run --rm -v "$PWD:/src" -w /src golang:1.26 sh -c 'go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 && make check'
```

Run the tests of one subject:

```bash
docker run --rm -v "$PWD:/src" -w /src golang:1.26 go test -race ./internal/snapshot/
```

Check the settings of a NAS without starting the service:

```bash
/persistent/unas-kit/ui/unas-kitd -validate -pool-id <pool id> -write-roles owner
```

## Dependencies

[Renovate](../.github/renovate.json) proposes the updates of the Go modules and of the GitHub Actions, grouped, on Monday mornings. It only acts once the Renovate app is installed on the repository.
