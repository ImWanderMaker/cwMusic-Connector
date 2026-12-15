# syntax=docker/dockerfile:1
# cwMusic Connect — 멀티스테이지 빌드 (SPDX-License-Identifier: AGPL-3.0-only)

# ---- 빌드 스테이지 ----
FROM golang:1.23-alpine AS build
WORKDIR /src

# 의존성 레이어 캐시를 위해 모듈 파일 먼저 복사한다. go.sum은 없을 수도 있다.
COPY go.mod go.sum* ./
RUN go mod download

COPY . .
# go.mod/go.sum을 소스 기준으로 정리한 뒤 정적 바이너리로 빌드한다.
RUN go mod tidy \
    && CGO_ENABLED=0 GOOS=linux go build \
        -trimpath -ldflags="-s -w" \
        -o /out/connect ./cmd/connect

# ---- 실행 스테이지 ----
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S -g 10001 connect \
    && adduser -S -D -H -u 10001 -G connect connect \
    && mkdir -p /data /config /backup \
    && chown -R connect:connect /data /config /backup

COPY --from=build /out/connect /usr/local/bin/connect

ENV CONNECT_ADDR=:8080 \
    CONNECT_DATA_DIR=/data \
    CONNECT_BACKUP_DIR=/backup

USER connect:connect
WORKDIR /data
VOLUME ["/data"]
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/connect"]
