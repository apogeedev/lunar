.PHONY: build run test

# Extra flags for the executable, e.g. make run ARGS="-addr 127.0.0.1:0"
ARGS ?=

build:
	go build -o bin/lunar ./cmd/lunar

run: build
	@./bin/lunar $(ARGS)

test:
	go test ./...
