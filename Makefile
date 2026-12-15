GO          ?= go
GOVULNCHECK ?= golang.org/x/vuln/cmd/govulncheck@v1.10.0
GOCACHE     ?= /tmp/whosqu-go-cache
export GOCACHE
PKGS        ?= ./...

.PHONY: build release packages packages-desktop test test-race test-bridge vet fmt-check vuln py-lint py-test e2e fleet-e2e verify-scrub predeploy bench-retrieval bench-capacity

# Dev build: native architecture, fixed GOCACHE, no -trimpath for fast incremental relinks.
build:
	@mkdir -p dist
	CGO_ENABLED=0 $(GO) build -p 4 -ldflags="-s -w" -o dist/ ./cmd/whosqu

# Static release builds for linux/amd64 and linux/arm64.
release:
	@mkdir -p dist/amd64 dist/arm64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -p 4 -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o dist/amd64/ ./cmd/...
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -p 4 -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o dist/arm64/ ./cmd/...
	cd cmd/whosqu-wa-bridge && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -p 4 -trimpath -ldflags="-s -w" -o ../../dist/amd64/whosqu-wa-bridge .
	cd cmd/whosqu-wa-bridge && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -p 4 -trimpath -ldflags="-s -w" -o ../../dist/arm64/whosqu-wa-bridge .

# Approved release packages (.pkg.tar.zst, .deb, .rpm), source tarball, and SHA256SUMS.txt.
VERSION ?= 0.0.2-alpha.1
NFPM    ?= github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.41.3
packages: release
	@mkdir -p dist/packages
	for arch in amd64 arm64; do \
		for fmt in archlinux deb rpm; do \
			ARCH=$$arch VERSION=$(VERSION) $(GO) run $(NFPM) package -f packaging/nfpm.yaml -p $$fmt -t dist/packages/ || exit 1; \
		done; \
	done
	git archive --format=tar.gz --prefix=whosqu-agents-$(VERSION)/ -o dist/packages/whosqu-agents-$(VERSION)-src.tar.gz HEAD
	cd dist/packages && sha256sum *.pkg.tar.zst *.deb *.rpm whosqu-agents-$(VERSION)-src.tar.gz > SHA256SUMS.txt

# Combined engine and prebuilt SuperDash desktop packages. abspath: nfpm rejects globs that contain "..".
SUPERDASH_DIR ?= ../superdash-whosqu
packages-desktop: release
	@mkdir -p dist/packages-desktop
	@set -e; for arch in amd64 arm64; do \
		case $$arch in amd64) unpacked="$(abspath $(SUPERDASH_DIR))/release/linux-unpacked" ;; arm64) unpacked="$(abspath $(SUPERDASH_DIR))/release/linux-arm64-unpacked" ;; esac; \
		if [ ! -d "$$unpacked" ]; then echo "Missing SuperDash unpacked tree: $$unpacked" >&2; exit 1; fi; \
		if [ ! -f "$$unpacked/chrome-sandbox" ]; then echo "Missing SuperDash chrome-sandbox: $$unpacked/chrome-sandbox" >&2; exit 1; fi; \
		if [ ! -f "$$unpacked/superdash-whosqu" ]; then echo "Missing SuperDash executable: $$unpacked/superdash-whosqu" >&2; exit 1; fi; \
		stage="dist/superdash-stage-$$arch"; rm -rf "$$stage"; mkdir -p "$$stage"; \
		cp -a "$$unpacked/." "$$stage/"; rm "$$stage/chrome-sandbox"; \
		for fmt in archlinux deb rpm; do \
			version=$$(./scripts/pkg-version.sh "$(VERSION)" "$$fmt"); \
			ARCH=$$arch VERSION=$$version SUPERDASH_UNPACKED="$$unpacked" SUPERDASH_STAGED="$$stage" $(GO) run $(NFPM) package -f packaging/nfpm-desktop.yaml -p $$fmt -t dist/packages-desktop/; \
		done; \
	done
	@for p in dist/packages-desktop/*.pkg.tar.zst; do \
		bsdtar -tf "$$p" | grep -qx 'opt/superdash-whosqu/resources/app.asar' || { echo "$$p: missing resources/app.asar" >&2; exit 1; }; \
	done
	cd dist/packages-desktop && sha256sum *.pkg.tar.zst *.deb *.rpm > SHA256SUMS.txt

test:
	CGO_ENABLED=0 $(GO) test -p 4 $(PKGS)

# Race detector requires CGO locally; never used for release builds.
test-race:
	CGO_ENABLED=1 $(GO) test -race -p 4 $(PKGS)

test-bridge:
	cd cmd/whosqu-wa-bridge && CGO_ENABLED=1 $(GO) test -race -p 4 ./...

vet:
	$(GO) vet ./... && $(GO) vet -tags e2e ./... && $(GO) vet -tags live ./... && $(GO) vet -tags eval ./... && $(GO) vet -tags bench ./...
	cd cmd/whosqu-wa-bridge && $(GO) vet ./...

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vuln:
	$(GO) run $(GOVULNCHECK) ./...
	cd cmd/whosqu-wa-bridge && $(GO) run $(GOVULNCHECK) ./...

py-lint:
	@if [ -d brain ]; then cd brain && uv run ruff check . && uv run ruff format --check .; else echo "py-lint: brain/ absent, skipped"; fi

py-test:
	@if [ -d brain ]; then cd brain && uv run pytest; else echo "py-test: brain/ absent, skipped"; fi

e2e:
	CGO_ENABLED=1 $(GO) test -race -p 4 -count=1 -tags e2e ./e2e/...

fleet-e2e:
	CGO_ENABLED=1 $(GO) test -race -p 4 -count=1 -tags e2e -run 'TestF165Fleet' ./e2e/...

# Public scrub gate (script owned by P10); fails if missing so the gate cannot pass silently.
verify-scrub:
	@test -x ./scripts/verify-scrub.sh || { echo "verify-scrub: ./scripts/verify-scrub.sh missing or not executable"; exit 1; }
	./scripts/verify-scrub.sh

predeploy: fmt-check vet test-race vuln py-lint py-test build e2e fleet-e2e
	WHOSQU_SCRUB_VULN_DONE=1 $(MAKE) verify-scrub

# Opt-in retrieval gate (English smoke test and the synthetic Spanish corpus of ADR 0003).
# Without WHOSQU_BENCH_BRAIN, scripts/bench-brain.sh starts a private brain with the
# llama-server and models cached under ~/.cache/whosqu-agent and stops it afterwards.
# With WHOSQU_BENCH_BRAIN=<socket> it uses a brain you started (key: 32 'B' bytes).
BENCH_TEST = $(GO) test -p 4 -count=1 -v -run RetrievalBenchmark ./internal/memory
bench-retrieval:
	@if [ -n "$(WHOSQU_BENCH_BRAIN)" ]; then \
		WHOSQU_BENCH_BRAIN=$(WHOSQU_BENCH_BRAIN) $(BENCH_TEST); \
	else \
		scripts/bench-brain.sh $(BENCH_TEST); \
	fi

# Capacity benchmark under a 2 vCPU / 4 GB confinement (fake model, no network). Run as: heavy make bench-capacity
bench-capacity:
	scripts/bench-capacity.sh
