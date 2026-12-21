# env-kernel images. Build one target per component:
#   docker build --target controller -t env-kernel/controller:dev .
#   docker build --target worker     -t env-kernel/worker:dev .
#   docker build --target sre-worker -t env-kernel/sre-worker:dev .
#   docker build --target fake-model -t env-kernel/fake-model:dev .
# scripts/up.sh does this and imports the images into the local cluster.

FROM golang:1.27-alpine AS build
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG NO_PROXY
ENV HTTP_PROXY=$HTTP_PROXY HTTPS_PROXY=$HTTPS_PROXY NO_PROXY=$NO_PROXY
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
COPY pkg/ pkg/
COPY examples/env-kernel-sre/ examples/env-kernel-sre/
RUN CGO_ENABLED=0 go build -trimpath -o /out/envkernel-controller ./cmd/envkernel-controller \
 && CGO_ENABLED=0 go build -trimpath -o /out/envkernel-worker ./cmd/envkernel-worker \
 && CGO_ENABLED=0 go build -trimpath -o /out/sre-worker ./examples/env-kernel-sre/cmd/sre-worker \
 && CGO_ENABLED=0 go build -trimpath -o /out/fake-model ./cmd/fake-model

FROM alpine:3.22 AS controller
RUN adduser -D -u 10001 envkernel
COPY --from=build /out/envkernel-controller /usr/local/bin/envkernel-controller
USER 10001
ENTRYPOINT ["/usr/local/bin/envkernel-controller"]

# The worker is the kernel executor (proposal, gate, evidence).
FROM alpine:3.22 AS worker
RUN apk add --no-cache git \
 && adduser -D -u 10001 envkernel \
 && git config --system --add safe.directory '*'
COPY --from=build /out/envkernel-worker /usr/local/bin/envkernel-worker
USER 10001
ENTRYPOINT ["/usr/local/bin/envkernel-worker"]

# The SRE tool executor runs the out-of-kernel Git config-rollback adapter.
FROM alpine:3.22 AS sre-worker
RUN apk add --no-cache git \
 && adduser -D -u 10001 envkernel \
 && git config --system --add safe.directory '*'
COPY --from=build /out/sre-worker /usr/local/bin/sre-worker
USER 10001
ENTRYPOINT ["/usr/local/bin/sre-worker"]

FROM alpine:3.22 AS fake-model
RUN adduser -D -u 10001 envkernel
COPY --from=build /out/fake-model /usr/local/bin/fake-model
USER 10001
ENTRYPOINT ["/usr/local/bin/fake-model"]
