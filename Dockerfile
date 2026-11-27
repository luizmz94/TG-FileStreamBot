# syntax=docker/dockerfile:1

# The builder always runs on the host's native platform and cross-compiles
# (pure Go, CGO disabled), so the multi-arch CI build doesn't run the Go
# compiler under QEMU emulation for linux/arm64.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app

# Dependencies first, so this layer stays cached until go.mod/go.sum change.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-w -s" -o /app/fsb ./cmd/fsb

FROM scratch
COPY --from=builder /app/fsb /app/fsb
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
# Documentation only; the real ports come from PORT / STATUS_PORT at runtime.
EXPOSE 8000 8001
ENTRYPOINT ["/app/fsb", "run"]
