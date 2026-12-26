# Checks and build of unas-kitd. Every target needs Linux and Go 1.26: on
# another system, run them in the golang:1.26 image (see docs/development.md).

# VERSION is the release the binary reports with -version.
VERSION ?= dev
COVERAGE_FLOOR := 85

.PHONY: check fmt vet lint test cover build vuln tidy

# check runs what the CI runs.
check: fmt vet lint cover build tidy vuln

# fmt fails when a file is not formatted.
fmt:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "run gofmt -w on the files above"; exit 1; }

vet:
	go vet ./...

# lint needs golangci-lint v2, built with the Go version of go.mod.
lint:
	golangci-lint run ./...

test:
	go test -race ./...

# cover runs the tests and fails under the coverage floor, measured over all packages.
cover:
	go test -race -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...
	@total=$$(go tool cover -func=coverage.out | awk '/^total:/ {sub("%","",$$3); print $$3}'); \
	echo "coverage: $$total %"; \
	awk -v t="$$total" -v f=$(COVERAGE_FLOOR) 'BEGIN { exit (t+0 < f) }' || { echo "coverage under $(COVERAGE_FLOOR) %"; exit 1; }

# build makes the binary of the NAS (arm64).
build:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o unas-kitd ./cmd/unas-kitd

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

# tidy fails when go.mod or go.sum would change.
tidy:
	go mod tidy -diff
