.PHONY: build run test smoke

# Extra flags for the executable, e.g. make run ARGS="-addr 127.0.0.1:0"
ARGS ?=

build:
	go build -o bin/lunar ./cmd/lunar

run: build
	@./bin/lunar $(ARGS)

test:
	go test ./...

# Browser smoke test of the packaged binary with a temporary data root.
smoke: build
	cd qa/smoke && npm install --no-audit --no-fund --silent && node smoke.mjs
