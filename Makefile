# ShotOpt - per-shot video encoding optimizer
#
# Every target here is a command that can be rerun to reproduce a number in the
# README. Nothing in this project reports a figure that does not come from one.

SHELL := /usr/bin/env bash
GO    ?= go
BIN   := bin/shotopt
PKG   := ./...
CONFIG ?= configs/default.json
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

# Sample clip parameters, kept in sync with the fetch script's defaults.
SOURCE_MODE  ?= png
START_FRAME  ?= 4800
CLIP_FRAMES  ?= 2880
CLIP         ?= work/sources/tos_$(SOURCE_MODE)_f$(START_FRAME)+$(CLIP_FRAMES).mkv
ARTIFACTS    ?= work/artifacts
MANIFEST     ?= $(ARTIFACTS)/shots.json
SHEET        ?= $(ARTIFACTS)/contact_sheet.png
GRID_INDEX   ?= $(ARTIFACTS)/grid.json
PLOTS        ?= $(ARTIFACTS)/plots
# Grid points worked on at once. Measured on an M4 (10 cores): the wall time
# flattens at 2, because one ffmpeg encode plus its VMAF pass already keeps
# about six cores busy. See DESIGN.md section 6.
GRID_JOBS    ?= 2
PY_PLOT      := $(if $(wildcard .venv/bin/python),./.venv/bin/python,python3)
SELECTION    ?= $(ARTIFACTS)/selection.json

# Phase 5 chaos batch. The clip and grid are smaller than the study's, because
# twenty runs have to redo real encode work and the full grid would take most
# of a day; configs/chaos.json records why and what is unchanged.
CHAOS_CONFIG     ?= configs/chaos.json
CHAOS_START      ?= 0
CHAOS_FRAMES     ?= 480
CHAOS_CLIP       ?= work/sources/chaos_f$(CHAOS_START)+$(CHAOS_FRAMES).mkv
CHAOS_ARTIFACTS  ?= work/chaos
CHAOS_REPORT     ?= $(CHAOS_ARTIFACTS)/chaos-report.json
CHAOS_PLOT       ?= $(CHAOS_ARTIFACTS)/recovery.png
CHAOS_RUNS       ?= 20
CHAOS_SEED       ?= 1
CHAOS_WORKERS    ?= 4
# A short lease keeps recovery fast enough to measure many times. The study's
# own runs use the config default; this is a test setting, not a recommendation.
CHAOS_LEASE      ?= 15
CHAOS_KILLS      ?= 2
CHAOS_PAUSES     ?= 1
CHAOS_DB_OUTAGES ?= 1
# Longer than one reap interval, or the outage can finish without a single
# query having been in flight and the run looks robust when it was lucky.
CHAOS_DB_DOWN    ?= 8
CHAOS_WINDOW     ?= 100
CHAOS_FLAGS      ?= -keep-going
HLS          ?= $(ARTIFACTS)/hls
TARGET_VMAF  ?=

.DEFAULT_GOAL := help

## help: list targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /'

## build: compile the CLI to bin/shotopt
build:
	@mkdir -p bin
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/shotopt

## test: run Go and Python unit tests
test: test-go test-python

## test-go: run Go unit tests
test-go:
	$(GO) test $(PKG)

## test-python: run the detector's unit tests (stdlib unittest, no deps)
test-python:
	python3 -m unittest discover -s python -p 'test_*.py'

## test-ffmpeg: run integration tests that need a real libsvtav1 + libvmaf build
test-ffmpeg:
	$(GO) test -tags ffmpeg -count=1 ./internal/ffx/

## test-race: run unit tests with the race detector
test-race:
	$(GO) test -race $(PKG)

## lint: gofmt check plus go vet
lint:
	@out=$$(gofmt -l ./cmd ./internal); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	$(GO) vet $(PKG)

## fmt: rewrite Go files with gofmt
fmt:
	gofmt -w ./cmd ./internal

## doctor: report machine and toolchain support
doctor: build
	./$(BIN) doctor -config $(CONFIG)

## source: download the CC-BY test source and cut the test clip
source:
	./scripts/fetch_source.sh --mode $(SOURCE_MODE) --start-frame $(START_FRAME) --frames $(CLIP_FRAMES)

## detect: PHASE 1 - find shot boundaries and write work/artifacts/shots.json
detect: build
	@test -s "$(CLIP)" || { echo "missing $(CLIP); run 'make source' first"; exit 1; }
	./$(BIN) detect -config $(CONFIG) -input "$(CLIP)" -v

## shots: validate the shot manifest and summarize it
shots: build
	./$(BIN) shots -config $(CONFIG)

## shots-list: validate the manifest and list every shot
shots-list: build
	./$(BIN) shots -config $(CONFIG) -list

## contact-sheet: PHASE 1 ACCEPTANCE - render every cut for visual review
contact-sheet:
	@test -s "$(MANIFEST)" || { echo "missing $(MANIFEST); run 'make detect' first"; exit 1; }
	python3 python/contact_sheet.py --manifest "$(MANIFEST)" --output "$(SHEET)"

## contact-sheet-review: render only the boundaries the two signals disagreed on
contact-sheet-review:
	@test -s "$(MANIFEST)" || { echo "missing $(MANIFEST); run 'make detect' first"; exit 1; }
	python3 python/contact_sheet.py --manifest "$(MANIFEST)" \
		--output "$(ARTIFACTS)/contact_sheet_review.png" --low-confidence-only

## grid: PHASE 2 ACCEPTANCE - encode and score every shot at every grid point
grid: build
	@test -s "$(MANIFEST)" || { echo "missing $(MANIFEST); run 'make detect' first"; exit 1; }
	./$(BIN) grid -config $(CONFIG) -manifest "$(MANIFEST)" -jobs $(GRID_JOBS)

## grid-dry: enumerate the search and report how much of it is already cached
grid-dry: build
	@test -s "$(MANIFEST)" || { echo "missing $(MANIFEST); run 'make detect' first"; exit 1; }
	./$(BIN) grid -config $(CONFIG) -manifest "$(MANIFEST)" -dry-run

## grid-status: summarize a completed grid search
grid-status: build
	./$(BIN) grid-status -config $(CONFIG) -index "$(GRID_INDEX)"

## grid-list: summarize the search and list every measured point
grid-list: build
	./$(BIN) grid-status -config $(CONFIG) -index "$(GRID_INDEX)" -list

## plots: PHASE 2 ACCEPTANCE - rate-quality plot per shot (needs 'make venv')
plots:
	@test -s "$(GRID_INDEX)" || { echo "missing $(GRID_INDEX); run 'make grid' first"; exit 1; }
	$(PY_PLOT) python/plot_rq.py --index "$(GRID_INDEX)" --out "$(PLOTS)"

## optimize: PHASE 3 - choose one encode per shot and build the baseline curves
optimize: build
	@test -s "$(GRID_INDEX)" || { echo "missing $(GRID_INDEX); run 'make grid' first"; exit 1; }
	./$(BIN) optimize -config $(CONFIG) -index "$(GRID_INDEX)" -out "$(SELECTION)" 		$(if $(TARGET_VMAF),-target-vmaf $(TARGET_VMAF))

## optimize-list: same, listing the encode chosen for every shot
optimize-list: build
	./$(BIN) optimize -config $(CONFIG) -index "$(GRID_INDEX)" -out "$(SELECTION)" -list 		$(if $(TARGET_VMAF),-target-vmaf $(TARGET_VMAF))

## package: PHASE 3 ACCEPTANCE - write the chosen shots as a playable HLS stream
package: build
	@test -s "$(SELECTION)" || { echo "missing $(SELECTION); run 'make optimize' first"; exit 1; }
	./$(BIN) package -config $(CONFIG) -selection "$(SELECTION)" -out "$(HLS)"

## bdrate: PHASE 3 ACCEPTANCE - BD-rate table against both baselines, plus the plot
bdrate:
	@test -s "$(SELECTION)" || { echo "missing $(SELECTION); run 'make optimize' first"; exit 1; }
	$(PY_PLOT) python/bdrate.py --selection "$(SELECTION)" --out "$(PLOTS)"

## results: PHASE 3 ACCEPTANCE - one command for the selection, stream, table and plots
results: optimize package bdrate plots
	@echo
	@echo "BD-rate table above; plots in $(PLOTS); stream in $(HLS)"

## serve: serve the artifacts over HTTP so the HLS stream can be opened in a browser
serve:
	@echo "open http://localhost:8000/hls/master.m3u8"
	@cd "$(ARTIFACTS)" && python3 -m http.server 8000

## run: PHASE 4 ACCEPTANCE - enqueue the DAG and run it on a pool of workers
run: build
	./$(BIN) run -config $(CONFIG) $(if $(WORKERS),-workers $(WORKERS)) $(if $(LEASE),-lease $(LEASE))

## run-fresh: same, but drop the job tables first
run-fresh: build
	./$(BIN) run -config $(CONFIG) -fresh $(if $(WORKERS),-workers $(WORKERS)) $(if $(LEASE),-lease $(LEASE))

## run-force: redo every job ignoring the cache; use this for scaling numbers
run-force: build
	./$(BIN) run -config $(CONFIG) -fresh -force $(if $(WORKERS),-workers $(WORKERS))

## worker: start one worker process against an already-enqueued run
worker: build
	./$(BIN) worker -config $(CONFIG) $(if $(WORKER_ID),-id $(WORKER_ID))

## status: show live progress of the current run
status: build
	./$(BIN) status -config $(CONFIG)

## watch: refresh the status until the run finishes
watch: build
	./$(BIN) status -config $(CONFIG) -watch 2s

## test-postgres: queue integration tests (needs 'make db-up')
test-postgres:
	go test -tags postgres -count=1 ./internal/queue/

# ---------------------------------------------------------------- phase 5

## chaos-clip: cut the short clip the chaos batch runs on
chaos-clip:
	./scripts/chaos_clip.sh --src "$(CLIP)" --start-frame $(CHAOS_START) --frames $(CHAOS_FRAMES)

## chaos-detect: detect shots on the chaos clip
chaos-detect: build
	@test -s "$(CHAOS_CLIP)" || { echo "missing $(CHAOS_CLIP); run 'make chaos-clip' first"; exit 1; }
	./$(BIN) detect -config $(CHAOS_CONFIG) -input "$(CHAOS_CLIP)" -v

## chaos-baseline: clean run whose selection every chaos run must reproduce
chaos-baseline: build
	./$(BIN) chaos-baseline -config $(CHAOS_CONFIG) -workers $(CHAOS_WORKERS) -lease $(CHAOS_LEASE)

## chaos: run the seeded chaos batch and check the invariants after each run
chaos: build
	./$(BIN) chaos -config $(CHAOS_CONFIG) -runs $(CHAOS_RUNS) -seed $(CHAOS_SEED) \
		-workers $(CHAOS_WORKERS) -lease $(CHAOS_LEASE) \
		-kills $(CHAOS_KILLS) -pauses $(CHAOS_PAUSES) \
		-db-restarts $(CHAOS_DB_OUTAGES) -db-down $(CHAOS_DB_DOWN) \
		-window $(CHAOS_WINDOW) $(CHAOS_FLAGS)

## chaos-report: summarize the batch and plot the recovery distribution
chaos-report:
	$(PY_PLOT) python/chaos_report.py --report $(CHAOS_REPORT) --plot $(CHAOS_PLOT)

## chaos-all: cut the clip, detect, build the baseline, run the batch, report
chaos-all: chaos-clip chaos-detect chaos-baseline chaos chaos-report

## sample: PHASE 0 ACCEPTANCE - encode 5 s with SVT-AV1 and print its VMAF
sample: build
	@test -s "$(CLIP)" || { echo "missing $(CLIP); run 'make source' first"; exit 1; }
	./$(BIN) sample -config $(CONFIG) -input "$(CLIP)" -seconds 5 -crf 32 -v

## sample-json: same as sample, as JSON
sample-json: build
	@test -s "$(CLIP)" || { echo "missing $(CLIP); run 'make source' first"; exit 1; }
	./$(BIN) sample -config $(CONFIG) -input "$(CLIP)" -seconds 5 -crf 32 -json

## db-up: start Postgres (used from Phase 4 on)
db-up:
	docker compose up -d postgres
	@echo "waiting for Postgres to accept connections..."
	@until docker compose exec -T postgres pg_isready -U shotopt -d shotopt >/dev/null 2>&1; do sleep 1; done
	@echo "postgres ready on localhost:$${SHOTOPT_PG_PORT:-5434}"

## db-down: stop Postgres, keeping its volume
db-down:
	docker compose down

## db-reset: stop Postgres and delete its data
db-reset:
	docker compose down -v

## venv: create the Python virtualenv for analysis and plots
venv:
	python3 -m venv .venv
	./.venv/bin/pip install --quiet --upgrade pip
	./.venv/bin/pip install --quiet -r python/requirements.txt
	@echo "activate with: source .venv/bin/activate"

## clean: remove build output (keeps downloaded sources)
clean:
	rm -rf bin work/artifacts

## distclean: remove build output and all downloaded sources
distclean: clean
	rm -rf work .venv

.PHONY: help build test test-go test-python test-ffmpeg test-race lint fmt doctor source \
	grid grid-dry grid-status grid-list plots \
	optimize optimize-list package bdrate results serve \
	run run-fresh run-force worker status watch test-postgres \
	chaos-clip chaos-detect chaos-baseline chaos chaos-report chaos-all \
	detect shots shots-list contact-sheet contact-sheet-review \
	sample sample-json db-up db-down db-reset venv clean distclean
