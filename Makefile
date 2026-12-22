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

.DEFAULT_GOAL := help

## help: list targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /'

## build: compile the CLI to bin/shotopt
build:
	@mkdir -p bin
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/shotopt

## test: run unit tests
test:
	$(GO) test $(PKG)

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

.PHONY: help build test test-race lint fmt doctor source sample sample-json db-up db-down db-reset venv clean distclean
