GO ?= go

.PHONY: test vet demo fmt build
test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

demo:
	$(GO) run ./cmd/envkernel-controller -demo

fmt:
	$(GO) fmt ./...

build:
	$(GO) build -o bin/envkernel-controller ./cmd/envkernel-controller
	$(GO) build -o bin/envkernel-worker ./cmd/envkernel-worker
	$(GO) build -o bin/envkernel-demo ./cmd/envkernel-demo
