# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH
# 构建号写进每条选路留痕；镜像里没有 .git，要从外面传：--build-arg GIT_SHA=$(git rev-parse --short=9 HEAD)
ARG GIT_SHA=dev

ENV CGO_ENABLED=0 \
    GOOS=${TARGETOS} \
    GOARCH=${TARGETARCH}

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY autorouter ./autorouter
COPY standalone ./standalone
COPY internal ./internal

RUN go build -trimpath -ldflags="-s -w -X autorouterd/standalone.Build=${GIT_SHA}" -o /out/autorouterd ./cmd/autorouterd

FROM alpine:3.22

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S autorouter \
    && adduser -S -G autorouter autorouter \
    && mkdir -p /app \
    && chown -R autorouter:autorouter /app

WORKDIR /app

COPY --from=builder /out/autorouterd /usr/local/bin/autorouterd

USER autorouter

EXPOSE 8310

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:8310/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/autorouterd"]
