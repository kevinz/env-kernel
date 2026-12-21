# Extension worker image. Build from the repository root so pkg/contract
# is in context (extension depends only on pkg/contract, never internal/*):
#   docker build -f examples/env-kernel-dataset/Dockerfile \
#     -t env-kernel-dataset/worker:dev .
FROM golang:1.27-alpine AS build
ARG HTTP_PROXY
ARG HTTPS_PROXY
ARG NO_PROXY
ENV HTTP_PROXY=$HTTP_PROXY HTTPS_PROXY=$HTTPS_PROXY NO_PROXY=$NO_PROXY
WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/contract/ pkg/contract/
COPY examples/env-kernel-dataset/ examples/env-kernel-dataset/
WORKDIR /src/examples/env-kernel-dataset
RUN go mod download
RUN CGO_ENABLED=0 go build -trimpath -o /out/dataset-worker ./cmd/dataset-worker

FROM alpine:3.22
RUN apk add --no-cache git \
 && adduser -D -u 10001 envkernel \
 && git config --system --add safe.directory '*'
COPY --from=build /out/dataset-worker /usr/local/bin/dataset-worker
USER 10001
ENTRYPOINT ["/usr/local/bin/dataset-worker"]
