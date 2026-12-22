# Extension image containing both gate-prometheus-worker and fake-exporter.
# Build from the repository root so pkg/contract is in context (extension
# depends only on pkg/contract, never internal/*):
#   docker build -f examples/env-kernel-gate-prometheus/Dockerfile \
#     -t env-kernel-gate-prometheus/worker:dev .
FROM golang:1.27-alpine AS build
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG NO_PROXY
ENV HTTP_PROXY=$HTTP_PROXY HTTPS_PROXY=$HTTPS_PROXY NO_PROXY=$NO_PROXY
WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/contract/ pkg/contract/
COPY examples/env-kernel-gate-prometheus/ examples/env-kernel-gate-prometheus/
WORKDIR /src/examples/env-kernel-gate-prometheus
RUN go mod download
RUN CGO_ENABLED=0 go build -trimpath -o /out/gate-prometheus-worker ./cmd/gate-prometheus-worker \
 && CGO_ENABLED=0 go build -trimpath -o /out/fake-exporter ./cmd/fake-exporter

FROM alpine:3.22
RUN apk add --no-cache git \
 && adduser -D -u 10001 envkernel \
 && git config --system --add safe.directory '*'
COPY --from=build /out/gate-prometheus-worker /usr/local/bin/gate-prometheus-worker
COPY --from=build /out/fake-exporter /usr/local/bin/fake-exporter
USER 10001
ENTRYPOINT ["/usr/local/bin/gate-prometheus-worker"]
