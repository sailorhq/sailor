# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=1.0.0

WORKDIR /src

# Cache module downloads independently of source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY pkg/ ./pkg/

# Build stateless v1 server and one-shot MongoDB migration tool.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" \
    -o /out/sailor ./cmd/sailor && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" \
    -o /out/sailor-migrate ./cmd/sailor-migrate

FROM alpine:3.21

RUN apk --no-cache add ca-certificates tzdata && \
    addgroup -g 1001 -S sailor && \
    adduser -u 1001 -S sailor -G sailor

WORKDIR /app

COPY --from=builder --chown=1001:1001 /out/sailor /app/sailor
COPY --from=builder --chown=1001:1001 /out/sailor-migrate /app/sailor-migrate

# Numeric UID:GID satisfies Kubernetes securityContext.runAsNonRoot checks.
USER 1001:1001

EXPOSE 7766

ENTRYPOINT ["/app/sailor"]
