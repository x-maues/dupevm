VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build images fetch rootfs serve test test-integration leak-test bench demo flake-demo lint clean

all: build images

build:
	go build -trimpath -ldflags '$(LDFLAGS)' -o bin/dupe ./cmd/dupe

images: fetch rootfs

fetch:
	./scripts/fetch.sh

rootfs:
	./scripts/build-rootfs.sh

serve: build
	./bin/dupe serve

test:
	go test ./...

test-integration:
	go test -tags integration -count=1 -v ./internal/daemon/

leak-test:
	DUPE_LEAK_N=1000 go test -tags integration -count=1 -v -run TestNoLeaks -timeout 30m ./internal/daemon/

bench: build
	./bin/dupe bench

demo:
	python3 examples/fork_race.py

flake-demo: build
	./examples/run_flaky_demo.sh

lint:
	gofmt -l . | (! grep .)
	go vet ./...
	go vet -tags integration ./...

clean:
	rm -f bin/dupe
