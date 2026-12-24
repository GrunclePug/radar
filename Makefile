# radar - news about your coding agents, on Discord
# See LICENSE file for copyright and license details.

include config.mk

all: build

build:
	mkdir -p bin
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(APP) ./cmd/$(APP)

# One dry cycle on a copy of the database: prints what it would post.
run:
	$(GO) run ./cmd/$(APP) run --once --dry-run

test:
	$(GO) test -v ./...

fmt:
	$(GO) fmt ./...

lint:
	$(GO) vet ./...
	$(GO) tool staticcheck ./...

vuln:
	$(GO) tool govulncheck ./...

clean:
	rm -rf bin/

install:
	mkdir -p $(DESTDIR)$(PREFIX)/bin $(DESTDIR)$(PREFIX)/share/systemd/user
	install -m 755 bin/$(APP) $(DESTDIR)$(PREFIX)/bin/$(APP)
	sed 's|@PREFIX@|$(PREFIX)|g' systemd/$(APP).service > $(DESTDIR)$(PREFIX)/share/systemd/user/$(APP).service

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/$(APP) $(DESTDIR)$(PREFIX)/share/systemd/user/$(APP).service

.PHONY: all build run test fmt lint vuln clean install uninstall
