.PHONY: ci build vet fmt lint test

ci: build vet fmt lint test

build:
	go build ./...

vet:
	go vet ./...

fmt:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

lint:
	golangci-lint run ./...

test:
	go test -race ./...
