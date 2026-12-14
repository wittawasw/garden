.PHONY: build migrate run run-production test fmt

build: host-client
	cd app && go build -trimpath -o ../bin/server ./cmd/server
	@if [ "$$(uname -s)" = Darwin ] && ! codesign --verify bin/server 2>/dev/null; then codesign --force --sign - bin/server; fi

migrate:
	umask 077 && bundle exec rake db:migrate

run:
	sh scripts/stop-dev.sh
	$(MAKE) build migrate
	overmind start -f Procfile --auto-restart web --can-die host

run-production:
	overmind start -f Procfile.production

test:
	cd app && go test -ldflags=-linkmode=external ./...

fmt:
	cd app && gofmt -w cmd internal

.PHONY: host-client host-downloads
host-client:
	cd app && go build -trimpath -o ../bin/garden-host ./cmd/garden-host
	@if [ "$$(uname -s)" = Darwin ] && ! codesign --verify bin/garden-host 2>/dev/null; then codesign --force --sign - bin/garden-host; fi

host-downloads:
	@set -e; for os in linux darwin; do for arch in amd64 arm64; do \
		(cd app && CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -o ../bin/downloads/garden-host-$$os-$$arch ./cmd/garden-host); \
	done; done
