.PHONY: ci build vet fmt test

ci: build vet fmt test

build:
	go build ./...

vet:
	go vet ./...

fmt:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

test:
	go test -race ./...
