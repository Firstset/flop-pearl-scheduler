VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
PREFIX  ?= /usr/local
CONFDIR ?= /etc/flop-pearl-scheduler
UNITDIR ?= /etc/systemd/system

.PHONY: build linux test bench docker install clean

# The binary for this machine.
build:
	CGO_ENABLED=0 go build -trimpath -ldflags='$(LDFLAGS)' -o bin/flop-pearl-scheduler .

# Static binaries for a miner host, with checksums. Build them anywhere and copy one over.
linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='$(LDFLAGS)' -o dist/flop-pearl-scheduler-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='$(LDFLAGS)' -o dist/flop-pearl-scheduler-linux-arm64 .
	cd dist && shasum -a 256 flop-pearl-scheduler-linux-* > SHA256SUMS

test:
	go vet ./...
	go test -race -count=1 ./...

# What the proxy adds to a request: BenchmarkProxy minus BenchmarkDirect.
bench:
	go test -run '^$$' -bench . -benchtime 3s -count 3 .

docker:
	docker build --build-arg VERSION=$(VERSION) -t flop-pearl-scheduler:$(VERSION) -t flop-pearl-scheduler:local .

# On the miner host, as root. An existing config file is kept.
install: build
	install -D -m 0755 bin/flop-pearl-scheduler $(DESTDIR)$(PREFIX)/bin/flop-pearl-scheduler
	install -D -m 0755 deploy/script/run.sh $(DESTDIR)$(PREFIX)/bin/flop-pearl-scheduler-run
	install -d -m 0755 $(DESTDIR)$(CONFDIR)
	[ -e $(DESTDIR)$(CONFDIR)/config.yaml ] || install -m 0600 config.example.yaml $(DESTDIR)$(CONFDIR)/config.yaml
	[ ! -d $(DESTDIR)$(UNITDIR) ] || install -m 0644 deploy/systemd/flop-pearl-scheduler.service $(DESTDIR)$(UNITDIR)/flop-pearl-scheduler.service

clean:
	rm -rf bin dist
