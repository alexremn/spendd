# Everything runs in Docker; no host Go toolchain is needed.
# Pinned by digest; bump the tag and the digest together. The single source of the Go
# toolchain: `make image` passes it to the Dockerfile, which has no copy. The digest is a
# multi-arch index, so the image build can run on any builder platform.
GO_IMAGE   ?= golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb
STATICCHECK ?= honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOVULNCHECK ?= golang.org/x/vuln/cmd/govulncheck@v1.9.0
SHELLCHECK_IMAGE ?= koalaman/shellcheck:v0.11.0@sha256:61862eba1fcf09a484ebcc6feea46f1782532571a34ed51fedf90dd25f925a8d
ACTIONLINT_IMAGE ?= rhysd/actionlint:1.7.12@sha256:b1934ee5f1c509618f2508e6eb47ee0d3520686341fec936f3b79331f9315667
PKG         ?= ./...
FILES       ?= .
FUZZTIME    ?= 30s
# A tag name may hold shell metacharacters; keep only what a version needs.
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null | tr -cd 'A-Za-z0-9._+-')
ifeq ($(VERSION),)
VERSION := dev
endif
HOST_OS     := $(shell uname -s | tr '[:upper:]' '[:lower:]')
HOST_ARCH   := $(shell uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')
# For the image's revision label, and the archives' fixed mtime (commit time, so dist/ of one
# commit is byte-for-byte reproducible). Without git both fall back.
COMMIT      := $(shell git rev-parse HEAD 2>/dev/null || echo none)
EPOCH       := $(shell git log -1 --format=%ct 2>/dev/null || echo 0)

DOCKER := docker run --rm \
	-v "$(CURDIR)":/src -w /src \
	-v spendd-gomod:/go/pkg/mod \
	-v spendd-gocache:/root/.cache/go-build \
	-e GOFLAGS=-buildvcs=false \
	$(GO_IMAGE)

.PHONY: build test cover fmt fmt-check vet lint lint-ci vuln prices-check check golden-update tidy demo example-check fuzz dist image image-check clean

build: ## cross-compile a static binary for this host into bin/spendd
	$(DOCKER) env CGO_ENABLED=0 GOOS=$(HOST_OS) GOARCH=$(HOST_ARCH) \
		go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/spendd ./cmd/spendd

test: ## unit + golden tests with the race detector
	$(DOCKER) go test -race -count=1 $(PKG)

cover: ## total statement coverage
	$(DOCKER) sh -c 'go test -count=1 -coverprofile=coverage.out ./... >/dev/null && go tool cover -func=coverage.out | tail -1'

fmt: ## format; FILES="a.go dir/" limits it to your own files
	$(DOCKER) gofmt -w $(FILES)

fmt-check:
	$(DOCKER) sh -c 'out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi'

vet:
	$(DOCKER) go vet ./...

lint:
	$(DOCKER) go run $(STATICCHECK) ./...

vuln: ## known vulnerabilities in the code paths we call (needs network)
	$(DOCKER) go run $(GOVULNCHECK) ./...

prices-check: ## compare the embedded price table with LiteLLM's price list (needs network)
	$(DOCKER) go run ./tools/pricecheck

check: fmt-check vet lint test lint-ci ## the gate: run before every commit

lint-ci: ## shellcheck the scripts, actionlint the workflows
	docker run --rm -v "$(CURDIR)":/src:ro -w /src $(SHELLCHECK_IMAGE) scripts/*.sh tools/*.sh
	docker run --rm -v "$(CURDIR)":/src:ro -w /src $(ACTIONLINT_IMAGE) .github/workflows/*.yml

golden-update: ## regenerate golden files after an intended output change
	$(DOCKER) go test -count=1 ./internal/cli -run Golden -update

fuzz: ## fuzz the OTLP decoders; not part of check (FUZZTIME=30s per target)
	$(DOCKER) go test ./internal/source -run '^$$' -fuzz FuzzAddJSON -fuzztime $(FUZZTIME)
	$(DOCKER) go test ./internal/source -run '^$$' -fuzz FuzzAddProto -fuzztime $(FUZZTIME)

tidy:
	$(DOCKER) go mod tidy

demo: ## the 2-minute demo on fixture data
	$(DOCKER) sh scripts/demo.sh

example-check: ## run examples/kubernetes-capture in Docker against the fixtures
	GO_IMAGE=$(GO_IMAGE) sh scripts/example-check.sh

# Release archives + checksums.txt in dist/, byte-for-byte reproducible for a given commit and
# VERSION (sorted entries, fixed mtime/owner/mode, gzip -n). tar and gzip run as separate steps,
# not a pipe: sh has no pipefail, so a failing tar would still leave a checksummed archive.
# The Go image has no zip(1); python3 writes the Windows archive instead.
DIST_VERSION = $(patsubst v%,%,$(VERSION))

define ZIP_PY
import sys, time, zipfile
out, stage, epoch = sys.argv[1:4]
when = time.gmtime(max(int(epoch), 315532800))[:6]  # zip cannot store dates before 1980
with zipfile.ZipFile(out, 'w') as z:
    for name in sorted(['LICENSE', 'NOTICE', 'README.md', 'spendd.exe']):
        info = zipfile.ZipInfo(name, when)
        info.compress_type = zipfile.ZIP_DEFLATED
        info.create_system = 3
        info.external_attr = (0o755 if name.endswith('.exe') else 0o644) << 16
        z.writestr(info, open(stage + '/' + name, 'rb').read())
endef
export ZIP_PY

dist: ## static release archives for linux/darwin amd64+arm64 and windows amd64, with checksums.txt
	rm -rf dist && mkdir dist
	$(DOCKER) env VERSION='$(VERSION)' VER='$(DIST_VERSION)' EPOCH='$(EPOCH)' ZIP_PY="$$ZIP_PY" \
		TZ=UTC LC_ALL=C CGO_ENABLED=0 \
		sh -ec 'for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do \
			os=$${t%/*}; arch=$${t#*/}; name=spendd_$${VER}_$${os}_$${arch}; \
			bin=spendd; [ $$os = windows ] && bin=spendd.exe; \
			stage=$$(mktemp -d); \
			GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "-s -w -X main.version=$$VERSION" -o $$stage/$$bin ./cmd/spendd; \
			cp LICENSE NOTICE README.md $$stage/; \
			chmod 644 $$stage/LICENSE $$stage/NOTICE $$stage/README.md; chmod 755 $$stage/$$bin; \
			if [ $$os = windows ]; then \
				python3 -I -c "$$ZIP_PY" dist/$$name.zip $$stage $$EPOCH; \
			else \
				tar -C $$stage --sort=name --mtime=@$$EPOCH --owner=0 --group=0 --numeric-owner --format=gnu \
					-cf $$stage.tar $$bin LICENSE NOTICE README.md; \
				gzip -9nc $$stage.tar > dist/$$name.tar.gz; \
			fi; \
		done; \
		cd dist && sha256sum *.tar.gz *.zip > checksums.txt'

IMAGE_TAGS  ?= spendd:$(VERSION)
IMAGE_FLAGS ?= --load

# Host-platform image by default. The release workflow overrides IMAGE_TAGS and IMAGE_FLAGS
# (--platform ... --push), so the build args are defined once.
image: ## container image spendd:$(VERSION) for this host
	docker buildx build $(IMAGE_FLAGS) $(addprefix -t ,$(IMAGE_TAGS)) \
		--build-arg GO_IMAGE=$(GO_IMAGE) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) .

# Smoke test of the built image: the stamped version and a numeric non-root user (the image has
# no shell, so the user is read from its config).
image-check: ## run `version` in spendd:$(VERSION) and check what it prints
	@set -eu; img=spendd:$(VERSION); \
	out=$$(docker run --rm $$img version); echo "$$out"; \
	[ "$$(printf '%s\n' "$$out" | head -n 1)" = "spendd $(VERSION)" ] || { echo "image-check: version does not print spendd $(VERSION)"; exit 1; }; \
	u=$$(docker image inspect --format '{{.Config.User}}' $$img); echo "image user: $$u"; \
	printf '%s\n' "$$u" | grep -Eq '^[1-9][0-9]*(:[1-9][0-9]*)?$$' || { echo "image-check: user must be numeric and not root"; exit 1; }

clean: ## remove build outputs
	rm -rf bin dist coverage.out

# Validation lab (lab/PLAN.md), Docker only. Nothing here prints keys or container environments;
# lab/.env is only ever tested for existence.
LAB_COMPOSE        := docker compose -f lab/compose.yaml -p spendd-lab
LAB_MODEL_SERVICES := invoice-summarizer support-rag search-api research-agent legacy-batch chat-frontend
LAB_DOWN           := $(LAB_COMPOSE) --profile tools down -v --remove-orphans
LAB_RUN_TOOL       := $(LAB_COMPOSE) --profile tools run --rm --build
LAB_SELFTEST_TRACES := lab/.work/capture/selftest/traces.jsonl
LAB_CHECK_FAILED   := lab/.work/check-failed
# One stack at a time on this host: the targets that bring the stack up take this lock first, so
# a second one refuses instead of tearing down the first one's stack. Released after the stack is
# down; a stack that would not come down keeps it.
LAB_LOCK           := lab/.work/run.lock
LAB_LOCK_SH = mkdir -p lab/.work && mkdir $(LAB_LOCK) 2>/dev/null || { \
	echo "refusing: $(LAB_LOCK) exists, so another lab-selftest, lab-preflight or lab-run holds the stack; if none is running (a killed one leaves it), make lab-down and rmdir $(LAB_LOCK)"; \
	exit 2; }
# Shell function: run the driver with its output also appended to the run's log, which lab-check
# scans; returns the driver's exit status.
LAB_DRIVE_SH = drive() { \
	st=$$(mktemp); mkdir -p lab/.work/logs; \
	{ "$$@" 2>&1; echo $$? > "$$st"; } | tee -ai "lab/.work/logs/$$LAB_RUN.log"; \
	s=$$(cat "$$st"); rm -f "$$st"; return "$${s:-1}"; }
# Shell text for lab-check, shared with the paid targets (inlined, not a recursive make, because
# make runs lines holding $(MAKE) even under -n). It scans everything under lab/.work; with
# $$for_run set it also requires that run's own capture and log, so other runs' files cannot make
# it pass. Any failure writes $(LAB_CHECK_FAILED), which blocks the paid targets until someone
# has looked and deleted it.
LAB_CHECK_SH = $(LAB_COMPOSE) --profile tools build -q tools && \
	docker run --rm -v "$(CURDIR)/lab/.work":/work:ro spendd-lab-tools python check_capture.py \
		$${for_run:+--require /work/capture/$$for_run/traces.jsonl --require /work/logs/$$for_run.log} \
		/work/capture /work/ledger.jsonl /work/logs /work/out --optional /work/bill || { \
		s=$$?; \
		echo "lab-check failed (exit $$s) at $$(date -u +%Y-%m-%dT%H:%M:%SZ)$${for_run:+ after $$for_run}. Its output names the files; delete this file once the cause is fixed." > $(LAB_CHECK_FAILED); \
		echo "lab-check failed: wrote $(LAB_CHECK_FAILED); lab-preflight and lab-run refuse to start until it is deleted"; \
		exit $$s; }

.PHONY: lab-build lab-test lab-selftest lab-preflight lab-run lab-check lab-bill lab-reconcile lab-down

# compose.yaml requires LAB_RUN, the capture directory; targets that capture nothing get a placeholder.
lab-build lab-test lab-check lab-bill lab-reconcile lab-down: export LAB_RUN = none
lab-selftest: export LAB_RUN = selftest
lab-preflight: export LAB_RUN = preflight
lab-run: export LAB_RUN = day$(DAY)
lab-preflight: LAB_DRIVER_ARGS = preflight
lab-run: LAB_DRIVER_ARGS = run --day $(DAY)

lab-build: ## build every lab image: services, driver and tools
	$(LAB_COMPOSE) --profile tools build

lab-test: ## free: driver, budget, capture-check and service-shell tests, compose and Collector config validation
	$(LAB_COMPOSE) --profile tools build driver tools invoice-summarizer
	docker run --rm -v "$(CURDIR)":/repo:ro spendd-lab-driver python -m pytest -q -p no:cacheprovider tests
	docker run --rm spendd-lab-tools python -m pytest -q -p no:cacheprovider tests
	docker run --rm --network none spendd-lab-invoice-summarizer python -m unittest common.test_shell
	$(LAB_COMPOSE) --profile tools config --quiet
	@status=0; $(LAB_COMPOSE) run --rm --no-deps collector validate --config=/etc/otelcol-contrib/config.yaml || status=$$?; \
	rmdir lab/.work/capture/none 2>/dev/null; exit $$status

# The Collector appends, so only spans written by this run count. The keys are set empty here,
# which wins over lab/.env in Compose, so the self-test stack never holds a key.
lab-selftest: export SPENDD_LAB_API_KEY =
lab-selftest: export SPENDD_LAB_ADMIN_KEY =
lab-selftest: ## free: every model service's lab.selftest span must reach the capture
	@set -eu; $(LAB_LOCK_SH); trap '$(LAB_DOWN) && rmdir $(LAB_LOCK)' EXIT; trap 'exit 130' INT TERM; \
	before=$$(cat $(LAB_SELFTEST_TRACES) 2>/dev/null | wc -l); \
	$(LAB_COMPOSE) up -d --build --wait; \
	$(LAB_RUN_TOOL) driver python -m driver selftest; \
	$(LAB_COMPOSE) stop $(LAB_MODEL_SERVICES) llm-gateway; \
	$(LAB_COMPOSE) stop collector; \
	found=$$(tail -n +$$((before + 1)) $(LAB_SELFTEST_TRACES) | jq -r '.resourceSpans[]? | (.resource.attributes[]? | select(.key == "service.name") | .value.stringValue) as $$s | .scopeSpans[]?.spans[]? | select(.name == "lab.selftest") | $$s' | sort -u); \
	missing=; for s in $(LAB_MODEL_SERVICES); do echo "$$found" | grep -qx "$$s" || missing="$$missing $$s"; done; \
	if [ -n "$$missing" ]; then echo "no lab.selftest span captured from:$$missing"; exit 1; fi; \
	echo "lab-selftest: a lab.selftest span from each of the six model services"

# Paid. Nothing starts while a lab-check failure is unresolved, without lab/.env, or when the
# driver's own guards refuse (checked first by a dry run, which makes no request), or while
# another target holds $(LAB_LOCK). The driver's output goes to the terminal and the run's log.
# Once the lock is held, every exit, Ctrl-C, SIGTERM and SIGHUP included, runs in this order: stop
# the model services and the gateway, stop the Collector, save the logs, lab-check for this run,
# tear down, release the lock. Further signals are ignored meanwhile, and the first failure is the
# exit status (3 from the driver: the run stopped early and is partial, see lab/PLAN.md).
lab-preflight lab-run: ## paid: preflight, or one day of traffic with DAY=n; then lab-check
	@set -u; \
	if [ "$@" = lab-run ]; then case "$(DAY)" in ''|0*|*[!0-9]*) echo "usage: make lab-run DAY=n, n a positive integer without leading zeros"; exit 2;; esac; fi; \
	if [ -e $(LAB_CHECK_FAILED) ]; then echo "refusing: $(LAB_CHECK_FAILED) exists, so an earlier lab-check failed; read it, fix the cause, then delete it"; exit 2; fi; \
	test -f lab/.env || { echo "lab/.env is missing: copy lab/.env.example to lab/.env and fill it in"; exit 2; }; \
	$(LAB_DRIVE_SH); \
	drive $(LAB_RUN_TOOL) -T -e LAB_BUDGET_USD driver python -m driver $(LAB_DRIVER_ARGS) --dry-run || exit $$?; \
	$(LAB_LOCK_SH); \
	fail=0; step() { "$$@" || { s=$$?; [ $$fail -ne 0 ] || fail=$$s; }; }; \
	finish() { \
		trap '' INT TERM HUP; trap - EXIT; \
		step $(LAB_COMPOSE) stop $(LAB_MODEL_SERVICES) llm-gateway; \
		step $(LAB_COMPOSE) stop collector; \
		mkdir -p lab/.work/logs; \
		step $(LAB_COMPOSE) logs --no-color >> "lab/.work/logs/$$LAB_RUN.log"; \
		( for_run=$$LAB_RUN; $(LAB_CHECK_SH) ) || { s=$$?; [ $$fail -ne 0 ] && [ $$fail -ne 3 ] || fail=$$s; }; \
		if $(LAB_DOWN); then rmdir $(LAB_LOCK); else s=$$?; [ $$fail -ne 0 ] || fail=$$s; fi; \
		exit $$fail; \
	}; \
	trap finish EXIT; \
	trap '[ $$fail -ne 0 ] || fail=130; exit' INT; \
	trap '[ $$fail -ne 0 ] || fail=143; exit' TERM; \
	trap '[ $$fail -ne 0 ] || fail=129; exit' HUP; \
	step $(LAB_COMPOSE) up -d --build --wait; \
	[ $$fail -ne 0 ] || step drive $(LAB_RUN_TOOL) -T -e LAB_BUDGET_USD driver python -m driver $(LAB_DRIVER_ARGS)

lab-check: ## free: canary and key scan over capture, ledger, logs and driver output
	@for_run="$(LAB_CHECK_FOR)"; $(LAB_CHECK_SH)

lab-bill: ## free: poll Anthropic's bill, compare it with the ledger, write bill/dayN.ok when it agrees
	@test -f lab/.env || { echo "lab/.env is missing: copy lab/.env.example to lab/.env and fill it in"; exit 2; }; \
	$(LAB_RUN_TOOL) -T tools python bill.py

# spendd itself, built from this checkout, reads the capture of every run in the ledger; a missing
# or empty file stops it. Each comparison gets its own directory, so an earlier one can't pass for it.
LAB_SPENDD = docker run --rm --network none -v "$(CURDIR)/lab":/lab:ro spendd-lab-spendd
lab-reconcile: ## free: spendd in each counting mode against the ledger and the saved bill
	@test -s lab/.work/bill/analytics-cost.json || { echo "no saved bill: run make lab-bill first"; exit 2; }
	$(MAKE) image IMAGE_TAGS=spendd-lab-spendd
	$(LAB_COMPOSE) --profile tools build -q tools
	@set -eu; runs=$$(jq -rs '[.[] | select(.type == "call").run] | unique | .[]' lab/.work/ledger.jsonl); files=; \
	for f in $$(for r in $$runs; do echo $$r/traces.jsonl $$r/metrics.jsonl; done); do \
		test -s lab/.work/capture/$$f || { echo "lab/.work/capture/$$f is missing or empty, but its run is in the ledger"; exit 2; }; \
		files="$$files /lab/.work/capture/$$f"; \
	done; \
	test -n "$$files" || { echo "the ledger has no calls"; exit 2; }; echo "runs:" $$runs; \
	dir=reconcile/$$(date -u +%Y-%m-%dT%H%M%SZ); mkdir -p lab/.work/reconcile; mkdir lab/.work/$$dir; \
	for mode in spans metrics auto; do \
		out=lab/.work/$$dir/$$mode; \
		$(LAB_SPENDD) analyze --count-from $$mode --teams /lab/teams.yaml --format json $$files > $$out-analysis.json; \
		$(LAB_SPENDD) reconcile --count-from $$mode --billing /lab/.work/bill/analytics-cost.json --format json $$files > $$out-bill.json; \
	done; \
	docker run --rm --network none -v "$(CURDIR)/lab/.work":/work spendd-lab-tools python reconcile.py /work/$$dir; \
	echo "saved in lab/.work/$$dir"

lab-down: ## stop and remove the lab stack
	$(LAB_DOWN)
