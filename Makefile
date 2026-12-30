.PHONY: build vet test lint fmt check changelog release-notes-sync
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

# Replace the GitHub release body for VERSION with its curated notes file.
# CI does this on its own when a notes PR merges after its tag; run it by
# hand to repair a release page published before that job existed.
release-notes-sync:
	@test -n "$(VERSION)" || (echo "usage: make release-notes-sync VERSION=vX.Y.Z" >&2 && exit 1)
	gh release edit $(VERSION) --notes-file "$$(go run ./tools/assemble-changelog -version $(VERSION) -notes-path)"

check: build lint test
