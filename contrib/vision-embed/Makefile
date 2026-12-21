PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin
BIN := vision-embed

.PHONY: build install test clean

build: $(BIN)

$(BIN): vision_embed.swift
	swiftc -O -whole-module-optimization \
		-framework Foundation \
		-framework CoreGraphics \
		-framework ImageIO \
		-framework Vision \
		vision_embed.swift -o $(BIN)

install: build
	mkdir -p $(BINDIR)
	install -m 0755 $(BIN) $(BINDIR)/$(BIN)

test: build
	./test.sh ./$(BIN)

clean:
	rm -f $(BIN)
