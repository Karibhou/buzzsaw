.PHONY: build vet test lint fmt check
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

check: build lint test
