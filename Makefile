.PHONY: build test test-prop difftest-naive difftest-oracle oracle-build fuzz fuzz-long perf soak fairness fairness-e2e itch-replay vet cover bench env-names check-emdash check up down clean

GO ?= go
PKGS ?= ./...

# Every build stamps the commit it came from, so /healthz can name it and the board can compare
# it against main (CLO-57). Override BUILD_SHA and BUILD_TIME to reproduce a stamp; build without
# them (a bare `go build`) and the binary honestly says "unknown".
BUILD_SHA ?= $(shell git rev-parse HEAD)
BUILD_TIME ?= $(shell date -u +%FT%TZ)
STAMP ?= -X main.buildSHA=$(BUILD_SHA) -X main.buildTime=$(BUILD_TIME)

build:
	$(GO) build -ldflags "$(STAMP)" ./...

# Unit tests with the invariant checker compiled in (debug tag) and the race detector on.
test:
	$(GO) test -tags debug -race $(PKGS)

# Property tests. RAPID_SEED=0 means "random seed each run"; CI pins it for reproducibility.
# The package list is ./difftest/ and NOT ./difftest/..., deliberately: -rapid.* are flags
# registered by the rapid library, so a test binary that does not import rapid rejects them and
# fails on flag parsing rather than on anything it tested. difftest/itch is such a package, and
# adding it on 2026-08-04 broke this target until 2026-08-08. Every TestProp lives in difftest/
# itself, so the narrow list loses no coverage. Widen it only alongside a rapid import.
RAPID_SEED ?= 1
RAPID_CHECKS ?= 1000
test-prop:
	$(GO) test -tags debug -race -run 'TestProp' ./difftest/ -rapid.seed=$(RAPID_SEED) -rapid.checks=$(RAPID_CHECKS)

# The reference engine in difftest/naive, compared against the real one command by command. No
# Java, no network: this is part of the ordinary test run and also runs on its own with more cases.
difftest-naive:
	$(GO) test -tags debug -race -run 'TestPropEngineAgreesWithTheOracle' ./difftest/ \
		-rapid.seed=$(RAPID_SEED) -rapid.checks=$(RAPID_CHECKS)

# The differential harness against exchange-core. Skips itself if the jar or the Java 11 runtime is
# missing, so it never blocks a plain test run. See difftest/QUIRKS.md.
ORACLE_JAVA_HOME ?= /opt/homebrew/opt/openjdk@11

difftest-oracle:
	$(GO) test -tags debug -v -run 'TestDifferentialAgainstExchangeCore' ./difftest/

# exchange-core needs a Java 11 runtime: it reaches JDK internals through Chronicle 2.19, which
# stopped working at 17.
oracle-build:
	cd difftest/oracle && JAVA_HOME=$(ORACLE_JAVA_HOME) mvn -B -q clean package
	@echo "oracle jar: difftest/oracle/target/clobber-oracle.jar"

# Fuzzing the two surfaces that parse bytes this process did not write: journal records and
# snapshots. Both are read exactly when a cell is coming back from a crash, so a panic or a hang
# there is the most expensive failure in the system.
FUZZTIME ?= 30s

fuzz:
	$(GO) test -run 'Fuzz' -fuzz FuzzDecodeCommand -fuzztime $(FUZZTIME) ./journal/
	$(GO) test -run 'Fuzz' -fuzz FuzzScanSegment  -fuzztime $(FUZZTIME) ./journal/
	$(GO) test -tags debug -run 'Fuzz' -fuzz FuzzRestoreState -fuzztime $(FUZZTIME) ./engine/

fuzz-long:
	$(MAKE) fuzz FUZZTIME=10m

# Performance, measured rather than asserted. Runs without the debug tag on purpose: the invariant
# checker walks every balance after every command, which is what we want in tests and not what a
# cell does in production.
# The timeout is 90m and not 30m because the recovery section builds its logs honestly: two flows
# of 100,000 commands each, appended one at a time through the real journal, so every one of them
# waits on its own fsync. That is thirteen minutes of setup on this machine before anything is
# measured, and it is the price of replaying a log that was actually written the way a cell writes
# one.
perf:
	CLOBBER_PERF=1 $(GO) test -run TestPerfReport -v -timeout 90m ./difftest/
	$(GO) test -run '^$$' -bench BenchmarkApplyOrder -benchmem ./difftest/

# A long run under realistic order flow with every invariant checked, which is how a slow drift
# shows up: something that is fine for a hundred commands and not for a million.
SOAK ?= 2000000

soak:
	CLOBBER_SOAK=$(SOAK) $(GO) test -tags debug -run TestSoak -v -timeout 60m ./difftest/

# What a noisy neighbour costs the tenants beside it. This is the M5.3 gate, written before the
# mechanism that satisfies it, so the number is honest rather than aspirational. No race detector:
# it floods a queue on purpose and the detector turns seconds into minutes.
fairness:
	CLOBBER_FAIRNESS=1 $(GO) test -run TestNoisyNeighbourQueued -v -timeout 20m ./difftest/

# The M5 gate (docs/BACKLOG.md W8-G2): the same fairness question, this time through a real
# gateway.Cell on a real on-disk journal, driven over HTTP with httptest, so the number comes from
# the ingress the scheduler actually sits in front of rather than from the standalone harness
# above (DECISIONS.md P7).
fairness-e2e:
	CLOBBER_FAIRNESS_E2E=1 $(GO) test -run TestFairnessEndToEnd -v -timeout 10m ./difftest/

# A full exchange day in ITCH 5.0 through the engine: that exchange's own matching as the oracle
# (see difftest/itch). Needs the raw day file, not committed (5.6 GB gz). The debug tag compiles
# in the invariant checker, which then runs after every command of the day; that is the point,
# and it is also why this takes hours (the order count check walks every book on every command).
# Drop -tags debug when measuring throughput instead of correctness. CLOBBER_ITCH_OUT moves the
# JSON report; by default it lands next to the input file.
# Absolute on purpose: go test runs with the package directory as its working
# directory, so a relative path here resolves inside difftest/ and never matches.
# The sample day as the venue published it, under its own file name, not committed and not
# renamed (the name is the provenance): whatever .gz sits in .data/itch is the day.
ITCH_FILE ?= $(firstword $(wildcard $(CURDIR)/.data/itch/*.gz))

itch-replay:
	CLOBBER_ITCH=$(ITCH_FILE) $(GO) test -tags debug -run TestItchReplay -v -timeout 600m ./difftest/

vet:
	$(GO) vet $(PKGS)

cover:
	$(GO) test -tags debug -coverprofile=coverage.out $(PKGS)
	$(GO) tool cover -func=coverage.out | tail -1

bench:
	$(GO) test -run '^$$' -bench . -benchmem $(PKGS)

# The env registry gate: every env var name the source references has an entry in
# deploy/env/manifest.toml. See docs/ENVIRONMENT.md. -v lists every manifest entry.
env-names:
	./scripts/env-names.sh

# The no-em-dash rule, enforced. One target so the workflows cannot drift apart on what
# "authored text" means, which is how the .html pages went unscanned until 2026-08-08. The scan is
# Python and not grep on purpose: see the note in the script.
check-emdash:
	@python3 scripts/check-emdash.py

check: vet test test-prop check-emdash

# The local stack: Postgres plus one cell. See README.md.
up:
	docker compose up --build -d --wait

down:
	docker compose --profile sim down

clean:
	rm -f coverage.out
	$(GO) clean -testcache
