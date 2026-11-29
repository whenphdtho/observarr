.PHONY: ui check build

ui:
	cd web && npm ci && npm run build && touch dist/.gitkeep

check:
	test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
	go vet ./...
	go test -race ./...

# The version is the git description of the checkout, or "dev" outside a git checkout.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build: ui
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o observarr ./cmd/observarr
