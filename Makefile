GO ?= go
IMAGE_TAG ?= dev

.PHONY: test vet demo mock-demo up down fmt build images verify
# One command, out of the box: local cluster + in-cluster kernel + five scenes.
# Requires Docker, bash, and curl/wget (if tools are missing); reuses host kubectl/k3d/kind or fetches pinned copies into .tools/.
demo:
	./scripts/up.sh
	./scripts/demo-five-scenes.sh

up:
	./scripts/up.sh

down:
	./scripts/down.sh

mock-demo:
	$(GO) run ./cmd/envkernel-controller -demo

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

build:
	$(GO) build -o bin/envkernel-controller ./cmd/envkernel-controller
	$(GO) build -o bin/envkernel-worker ./cmd/envkernel-worker
	$(GO) build -o bin/sre-worker ./examples/env-kernel-sre/cmd/sre-worker
	$(GO) build -o bin/fake-model ./cmd/fake-model
	# Legacy M2 direct-to-Temporal debug CLI (cmd/envkernel-demo) is excluded from default builds.

images:
	@build_args=""; host_net=""; \
	for var in HTTP_PROXY HTTPS_PROXY http_proxy https_proxy; do \
	  eval "val=\$${var}"; \
	  if [ -n "$$val" ]; then \
	    case "$$val" in *127.0.0.1*|*localhost*) host_net="--network=host" ;; esac; \
	    build_args="$$build_args --build-arg $$var=$$val"; \
	  fi; \
	done; \
	for var in NO_PROXY no_proxy; do \
	  eval "val=\$${var}"; \
	  if [ -n "$$val" ]; then \
	    build_args="$$build_args --build-arg $$var=$$val"; \
	  fi; \
	done; \
	for target in controller worker sre-worker fake-model; do \
	  echo "docker build $$host_net $$build_args --target $$target -t env-kernel/$$target:$(IMAGE_TAG) ."; \
	  docker build $$host_net $$build_args --target "$$target" -t "env-kernel/$$target:$(IMAGE_TAG)" . || exit 1; \
	done

# Full verification: vet/test (root + dataset + gate-prometheus modules) ->
# five-scene demo -> dataset extension -> gate-prometheus extension (two acts).
# Any failure exits non-zero with a step summary.
verify:
	./scripts/verify.sh
