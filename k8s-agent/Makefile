VERSION ?= 2.0.0-dev
LDFLAGS := -X github.com/cortexapps/axon/k8s-agent/internal/version.Version=$(VERSION)

.PHONY: test test-race vet build

test: vet
	go test ./...

test-race:
	go test -race ./...

vet:
	go vet ./...

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/k8s-agent .
