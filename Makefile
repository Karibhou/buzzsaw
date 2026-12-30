.PHONY: build vet test lint fmt check changelog
BIN := bin/buzzsaw

build:
	go build -o $(BIN) ./cmd/buzzsaw

vet:
	go vet ./...

test:
	go test -p 2 ./...

fmt:
	gofmt -s -w .

lint:
	@test -z "$$(gofmt -s -l .)" || (gofmt -s -l . && echo "gofmt needed" && exit 1)
	go vet ./...
	go run ./tools/checkdupl
	go run ./tools/assemble-changelog -check
	go run ./tools/checkdashes

changelog:
	@test -n "$(VERSION)" || (echo "usage: make changelog VERSION=vX.Y.Z" >&2 && exit 1)
	go run ./tools/assemble-changelog -version $(VERSION)

check: build lint test
