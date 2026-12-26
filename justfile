set shell := ["bash", "-euo", "pipefail", "-c"]

version := `git describe --tags --always --dirty 2>/dev/null || echo dev`
commit := `git rev-parse --short HEAD 2>/dev/null || echo none`
date := `date -u +%Y-%m-%dT%H:%M:%SZ`
pkg := "msw/internal/buildinfo"
ldflags := "-s -w -X " + pkg + ".Version=" + version + " -X " + pkg + ".Commit=" + commit + " -X " + pkg + ".Date=" + date
targets := "linux/amd64 linux/arm64 darwin/arm64"
bindir := env("BINDIR", home_directory() / "bin")

default:
    @just --list

# Build msw for this machine into ./bin
build:
    CGO_ENABLED=0 go build -trimpath -ldflags '{{ ldflags }}' -o bin/msw ./cmd/msw

# Build and install msw into BINDIR (default ~/bin)
install: build
    install -d '{{ bindir }}'
    install -m 0755 bin/msw '{{ bindir }}/msw'
    @echo "installed {{ bindir }}/msw"

# Remove msw from BINDIR
uninstall:
    rm -f '{{ bindir }}/msw'

# Cross-compile static binaries for all release targets into ./dist
build-all:
    for t in {{ targets }}; do \
      os="${t%/*}"; arch="${t#*/}"; \
      CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags '{{ ldflags }}' -o "dist/msw_${os}_${arch}" ./cmd/msw; \
    done

test:
    go test ./...

lint: lint-go lint-yaml

lint-go:
    test -z "$(gofmt -l .)" || { gofmt -l .; exit 1; }
    go vet ./...
    if command -v golangci-lint >/dev/null; then golangci-lint run; else echo "golangci-lint not installed, skipped"; fi

lint-yaml:
    yamllint -c .yamllint .

# Local release build (needs goreleaser and a git repository)
snapshot:
    goreleaser release --snapshot --clean

clean:
    rm -rf bin dist

# Integration tests in a podman container (debian or fedora)
itest distro="debian":
    MSW_ITEST_DISTRO={{ distro }} go test -tags integration -count=1 -timeout 45m -v ./test/integration/

itest-debian: (itest "debian")

itest-fedora: (itest "fedora")
