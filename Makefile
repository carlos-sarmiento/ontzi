.PHONY: check build test release

VERSION ?= dev

check:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet ./...
	go test -race -count=1 ./...
	# The relay's close ordering is timing-dependent; repeat it.
	go test -count=50 -run TestProxy ./internal/sshproxy

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/ontzi ./cmd/ontzi

release:
	bash scripts/package-release.sh

test:
	go test -count=1 ./...
