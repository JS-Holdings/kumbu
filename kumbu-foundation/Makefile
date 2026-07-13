VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  = -s -w -X main.version=$(VERSION)

.PHONY: build run demo test test-race test-full lint tidy docker bench clean

build: ## static binary → ./kumbu-bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o kumbu-bin ./cmd/kumbu

run: build ## collect the local Docker socket → ./kumbu.db on :8686
	./kumbu-bin

demo: ## synthetic in-memory demo, no Docker needed
	go run ./cmd/kumbu -demo

test: ## unit tests + in-process conformance (skips dockerized backends)
	go test -short ./...

test-race: ## race detector (CI gate)
	go test -race -short ./...

test-full: ## everything, incl. Postgres/ClickHouse conformance via docker
	go test ./...

lint: ## gofmt (must be clean) + vet
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet ./...

tidy:
	go mod tidy

docker: ## build the container image
	docker build --build-arg VERSION=$(VERSION) -t kumbu:$(VERSION) -t kumbu:latest .

bench:
	go test -bench=. -benchmem ./internal/store/...

clean:
	rm -f kumbu-bin kumbu.db kumbu.db-* kumbu-meta.db kumbu-meta.db-* kumbu.log
