include config.mk

PREFIX ?= /usr/local
DESTDIR ?=

.PHONY: all build clean run test fmt lint vuln install

all: build

build:
	@mkdir -p bin
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.Version=$(VERSION)" -o bin/specula ./cmd/specula

clean:
	rm -rf bin/

run: build
	./bin/specula

test:
	$(GO) test -v ./...

fmt:
	$(GO) fmt ./...

lint:
	$(GO) vet ./...
	$(GO) tool staticcheck ./...

vuln:
	$(GO) tool govulncheck ./...

install: build
	install -d $(DESTDIR)$(PREFIX)/bin
	install -m 755 bin/specula $(DESTDIR)$(PREFIX)/bin/specula
