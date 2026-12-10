FROM node:26.12.1-bookworm AS frontend-builder

WORKDIR /workspace

# cache frontend deps
COPY package.json package-lock.json ./
RUN npm ci
COPY web/package.json web/package-lock.json ./web/
RUN npm --prefix web ci

COPY . ./
RUN npm run build

FROM golang:1.27.3-bookworm AS builder

WORKDIR /workspace

# cache deps
COPY go.mod go.sum ./
RUN --mount=type=cache,target=$GOPATH/pkg/mod go mod download

COPY . ./
COPY --from=frontend-builder /workspace/assets /workspace/assets

# build the final binary
RUN --mount=type=cache,target=$GOPATH/pkg/mod CGO_ENABLED=1 GOOS=linux go build -ldflags='-s -w' -trimpath -o app .

# yt-dlp is feedlr's only source of YouTube stream URLs. Its standalone build
# bundles Python and the JS challenge solver, which runs on Deno.
FROM debian:stable-slim AS ytdlp
ARG TARGETARCH
ARG YTDLP_VERSION=2026.12.06
ADD --checksum=sha256:babeaad74de6d6457ea026b3934fff8de57e0d65a353d93895957af07c427046 https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp_linux /ytdlp/amd64
ADD --checksum=sha256:08f4e51c5b8ed97db1a9ee4b0a30d4865472223f8ebb8684dc343f726e2cac31 https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp_linux_aarch64 /ytdlp/arm64
RUN install -m 0755 /ytdlp/${TARGETARCH} /usr/local/bin/yt-dlp

FROM denoland/deno:bin-2.9.9 AS deno

FROM debian:stable-slim

RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg && rm -rf /var/lib/apt/lists/*

COPY --from=ytdlp /usr/local/bin/yt-dlp /usr/local/bin/yt-dlp
COPY --from=deno /deno /usr/local/bin/deno
# yt-dlp caches YouTube's player code; the app user has no writable home.
ENV XDG_CACHE_HOME=/tmp/cache DENO_DIR=/tmp/cache/deno

ENV TZ=Etc/UTC
ENV ZONEINFO=/zoneinfo.zip
COPY --from=builder /usr/local/go/lib/time/zoneinfo.zip /
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

COPY --from=builder /workspace/app /usr/bin/app

ENTRYPOINT [ "app" ]
