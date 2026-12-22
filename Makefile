.PHONY: check lint test test-fast fuzz fmt

check: fmt lint test

fmt:
	@test -z "$$(gofmt -l $$(find . -name '*.go' -not -path './vendor/*' -not -path '*/_examples/*'))" || \
		(echo "unformatted Go files; run gofmt -w"; exit 1)

lint:
	go vet ./...
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	else \
		echo "golangci-lint not installed; skipping"; \
	fi

test:
	go test -race -count=1 ./...

test-fast:
	go test -count=1 ./...

fuzz:
	go test -run=^$$ -fuzz=Fuzz -fuzztime=5s . ./workspace ./tools/fs ./tools/web ./llm/openaiprov ./sessionstore
