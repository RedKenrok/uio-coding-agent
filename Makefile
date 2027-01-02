TAGS := sqlite_omit_load_extension
VERSION ?= dev
REVISION := $(shell git describe --always --dirty 2>/dev/null || echo unknown)
BUILD_FLAGS := -X github.com/RedKenrok/uio-coding-agent/internal/buildinfo.Version=$(VERSION) -X github.com/RedKenrok/uio-coding-agent/internal/buildinfo.Revision=$(REVISION)
.PHONY: dev test release bench darwin-arm64

dev:
	go build -tags 'libsqlite3 sqlite_omit_load_extension' -ldflags '$(BUILD_FLAGS)' -o bin/uio ./cmd/uio

# The tests drive the real binary through hooks that only a build with the uio_test tag contains, such as UIO_TEST_PAUSE and the fake tool. Release targets never set the tag. Running ./e2e after unit and tool packages avoids APFS fsync and memory contention and surfaces unit failures sooner.
TEST_PARALLEL ?= 4
test: test-scripts test-unit
	UIO_TEST_BINARY='$(CURDIR)/bin/uio-test' go test -count=1 -tags '$(TAGS)' ./e2e

# Checks the script for stacked pull requests on a throwaway repository.
.PHONY: test-scripts
test-scripts:
	sh tools/test-update-stack.sh

# The Git hook runs only these, because the e2e tests take about a minute more.
.PHONY: test-unit
test-unit:
	go build -tags '$(TAGS) uio_test' -o bin/uio-test ./cmd/uio
	UIO_TEST_BINARY='$(CURDIR)/bin/uio-test' go test -count=1 -p $(TEST_PARALLEL) -tags '$(TAGS)' ./cmd/... ./internal/... ./tools/...

release: darwin-arm64

# uio supports macOS 26 and later, so the binary records that version. The compiler flag does this rather than MACOSX_DEPLOYMENT_TARGET, because the Go build cache ignores that variable and could reuse C objects built for another version.
MACOS_MINIMUM := -mmacosx-version-min=26.0
RELEASE_ENV := CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 CC=clang CGO_CFLAGS='-O2 -g $(MACOS_MINIMUM)' CGO_LDFLAGS='$(MACOS_MINIMUM)'

darwin-arm64:
	$(RELEASE_ENV) go build -trimpath -tags '$(TAGS)' -ldflags '$(BUILD_FLAGS)' -o dist/uio-darwin-arm64 ./cmd/uio

# Profiling builds add the uio_profile tag, which links runtime/pprof and runtime/trace and
# lets UIO_PROFILE write a CPU profile and an execution trace. Release targets never set the
# tag, so a release binary ignores the variable; otherwise these match the release flags so
# the profiling overhead can be measured against them.
.PHONY: profile-darwin-arm64
profile-darwin-arm64:
	$(RELEASE_ENV) go build -trimpath -tags '$(TAGS) uio_profile' -ldflags '$(BUILD_FLAGS)' -o dist/uio-darwin-arm64-profile ./cmd/uio

.PHONY: package sign-release smoke
# The release downloads live on the repository's GitHub release of the version, so a release build needs only VERSION.
RELEASE_BASE_URL ?= https://github.com/RedKenrok/uio-coding-agent/releases/download/v$(VERSION)

package:
	go run ./tools/release -version '$(VERSION)' -base-url '$(RELEASE_BASE_URL)'

sign-release:
	sh tools/notarize.sh

smoke:
	sh tools/smoke.sh '$(UIO_BINARY)'

bench:
	go test -tags '$(TAGS)' -run '^$$' -bench . -benchmem ./internal/store
	$(MAKE) startup-bench

.PHONY: startup-bench
startup-bench:
	go build -trimpath -tags '$(TAGS)' -o bin/uio-bench-target ./cmd/uio
	go run -tags '$(TAGS)' ./tools/bench ./bin/uio-bench-target

.PHONY: lint
lint:
	golangci-lint run ./...
	golangci-lint fmt --diff

.PHONY: vet race vulnerabilities check hooks publish publish-tap
vet:
	go vet -tags '$(TAGS)' ./...

race:
	go test -race -tags '$(TAGS)' ./...

# Reports known vulnerabilities in the code that uio calls. It needs the network.
vulnerabilities:
	go run golang.org/x/vuln/cmd/govulncheck@latest -tags '$(TAGS)' ./...

# Runs every check. `make publish` runs it before a release.
check: lint vet test race vulnerabilities

# Turns on the Git hook that checks each commit.
hooks:
	git config core.hooksPath .githooks

# Checks, builds and publishes a release from this Mac, such as `make publish VERSION=1.2.3`.
publish:
	@sh tools/publish.sh '$(VERSION)'

# Repeats only the tap update of a published release.
publish-tap:
	@sh tools/publish-tap.sh '$(VERSION)'

BENCH_BINARY ?= dist/uio-darwin-arm64
.PHONY: performance-bench
performance-bench: darwin-arm64
	@for protocol in openai-responses openai-chat anthropic gemini; do go run -tags '$(TAGS)' ./tools/bench --binary '$(BENCH_BINARY)' --protocol $$protocol --turns 0,empty,1,10,100,1000 $(BENCH_ARGS) || exit; done
