BINARY  := pau
PREFIX  ?= /usr/local
BINDIR  ?= $(PREFIX)/bin
DESTDIR ?=

.PHONY: build test install uninstall clean

build:
	go build -o $(BINARY) .

test:
	go test -race ./...
	go vet ./...

install:
	install -d "$(DESTDIR)$(BINDIR)"
	install -m 0755 $(BINARY) "$(DESTDIR)$(BINDIR)/$(BINARY)"

uninstall:
	rm -f "$(DESTDIR)$(BINDIR)/$(BINARY)"

clean:
	rm -f $(BINARY)
