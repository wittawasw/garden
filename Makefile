.PHONY: build migrate run test fmt

build:
	cd app && go build -trimpath -o ../bin/server ./cmd/server
	@if [ "$$(uname -s)" = Darwin ] && ! codesign --verify bin/server 2>/dev/null; then codesign --force --sign - bin/server; fi

migrate:
	umask 077 && GARDEN_DATA_DIR="$${GARDEN_DATA_DIR:-.garden}" bundle exec rake db:migrate

run: build migrate
	./bin/server

test:
	cd app && go test -ldflags=-linkmode=external ./...

fmt:
	cd app && gofmt -w cmd internal
