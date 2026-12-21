GO      ?= go
TAGS    ?= sqlite_fts5
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS ?= -X main.version=$(VERSION)

.PHONY: test test-lite vet build install stats fmt

# Full suite, with the trigram index compiled in.
test:
	$(GO) test -tags $(TAGS) -count=1 ./...

# Same suite without FTS5: exercises the folded-text fallback.
test-lite:
	$(GO) test -count=1 ./...

vet:
	$(GO) vet -tags $(TAGS) ./...

build:
	$(GO) build -tags $(TAGS) -ldflags '$(LDFLAGS)' -o mezzenger ./cmd/mezzenger

install:
	$(GO) install -tags $(TAGS) -ldflags '$(LDFLAGS)' ./cmd/mezzenger

# Print the archive summary without starting the MCP server.
stats:
	$(GO) run -tags $(TAGS) ./cmd/mezzenger -stats

fmt:
	gofmt -l -w .
