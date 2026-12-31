# Multi-stage runtime image for env-kernel-service-binding extension.
# Build from repository root so pkg/contract is in context (unidirectional
# dependency: extension imports only envkernel.io/kernel/pkg/contract):
#   docker build -f examples/env-kernel-service-binding/Dockerfile \
#     -t env-kernel-service-binding/runtime:dev .
FROM golang:1.27-alpine AS build
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG NO_PROXY
ARG GOPROXY=https://proxy.golang.org,direct
ENV HTTP_PROXY=$HTTP_PROXY HTTPS_PROXY=$HTTPS_PROXY NO_PROXY=$NO_PROXY \
    GOPROXY=$GOPROXY
WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/contract/ pkg/contract/
COPY examples/env-kernel-service-binding/go.mod examples/env-kernel-service-binding/go.sum examples/env-kernel-service-binding/
WORKDIR /src/examples/env-kernel-service-binding
RUN go mod download
COPY examples/env-kernel-service-binding/cmd/ cmd/
COPY examples/env-kernel-service-binding/internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -o /out/binding-controller ./cmd/binding-controller \
 && CGO_ENABLED=0 go build -trimpath -o /out/risk-service ./cmd/risk-service \
 && CGO_ENABLED=0 go build -trimpath -o /out/service-caller-worker ./cmd/service-caller-worker \
 && CGO_ENABLED=0 go build -trimpath -o /out/dataplane-probe ./cmd/dataplane-probe

FROM alpine:3.22
RUN adduser -D -u 10001 envkernel
COPY --from=build /out/binding-controller /usr/local/bin/binding-controller
COPY --from=build /out/risk-service /usr/local/bin/risk-service
COPY --from=build /out/service-caller-worker /usr/local/bin/service-caller-worker
COPY --from=build /out/dataplane-probe /usr/local/bin/dataplane-probe
USER 10001
ENTRYPOINT ["/usr/local/bin/risk-service"]
