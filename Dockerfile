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

# yt-dlp is feedlr's only source of YouTube stream URLs. Its one-directory
# build bundles Python without unpacking itself on every run, as the one-file
# build does. Its JS challenge solver runs on Deno.
FROM debian:stable-slim AS ytdlp
ARG TARGETARCH
ARG YTDLP_VERSION=2026.12.06
RUN apt-get update && apt-get install -y --no-install-recommends unzip && rm -rf /var/lib/apt/lists/*
ADD --checksum=sha256:a8ecb0d968723bfadfe7df1f68153ac9e95f61beec5382b0f5059081b66969f3 https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp_linux.zip /ytdlp/amd64.zip
ADD --checksum=sha256:8e6009b3e511786531c1a34d33f8d6e0b77ac2821a2d345a5052010e6de1d71b https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp_linux_aarch64.zip /ytdlp/arm64.zip
RUN unzip -q /ytdlp/${TARGETARCH}.zip -d /opt/yt-dlp && mv /opt/yt-dlp/yt-dlp_linux* /opt/yt-dlp/yt-dlp

FROM denoland/deno:bin-2.9.9 AS deno

FROM debian:stable-slim

RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg && rm -rf /var/lib/apt/lists/*

COPY --from=ytdlp /opt/yt-dlp /opt/yt-dlp
RUN ln -s /opt/yt-dlp/yt-dlp /usr/local/bin/yt-dlp
COPY --from=deno /deno /usr/local/bin/deno
# yt-dlp caches YouTube's player code; the app user has no writable home.
ENV XDG_CACHE_HOME=/tmp/cache DENO_DIR=/tmp/cache/deno

ENV TZ=Etc/UTC
ENV ZONEINFO=/zoneinfo.zip
COPY --from=builder /usr/local/go/lib/time/zoneinfo.zip /
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

COPY --from=builder /workspace/app /usr/bin/app

ENTRYPOINT [ "app" ]
