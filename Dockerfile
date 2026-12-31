# syntax=docker/dockerfile:1
# Tesea: single container — Go binary + embedded PostgreSQL 17
# (entrypoint.sh initdb/pg_ctl, PG on localhost:5432 only, data /data/pgdata).
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . ./
# Icons ship as .b64 in git (binary-safe snapshot); decode if PNGs absent.
RUN for f in internal/web/static/icons/*.png.b64 internal/mediaweb/static/icons/*.png.b64; do [ -f "${f%.b64}" ] || base64 -d "$f" > "${f%.b64}"; done
# dev placeholder on purpose: bare `docker build` must not
# report a stale release number. Release builds pass
# --build-arg VERSION=x.y.z (Makefile / CI).
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X github.com/cpx8906115/Tesee/internal/server.Version=$VERSION" \
    -o /out/tesea ./cmd/tesea

# Image trim (2026-12-15): PG JIT is off in entrypoint.sh and the
# postgres binary does not link LLVM (only llvmjit.so does), so
# libLLVM (~182MB) + bitcode (~23MB) + static libs/headers are
# dead weight. A plain `RUN rm` in the final image would not
# shrink it (base layer stays), so stage the PG runtime, trim
# there, and copy into a bare alpine. Verified: extensions in
# use are plpgsql + pg_trgm only, both kept; entrypoint needs
# sh/coreutils/gosu + zoneinfo + CA certs, all copied.
FROM postgres:17-alpine AS pg
RUN rm -rf /usr/lib/libLLVM* \
      /usr/local/lib/postgresql/bitcode \
      /usr/local/lib/postgresql/llvmjit.so \
      /usr/local/lib/postgresql/llvmjit_types.bc \
      /usr/local/lib/*.a /usr/local/include \
      /usr/local/lib/postgresql/pgxs

FROM alpine:3.25
COPY --from=pg /usr/local /usr/local
COPY --from=pg /usr/lib /usr/lib
COPY --from=pg /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=pg /usr/share/icu /usr/share/icu
COPY --from=pg /etc/ssl /etc/ssl
RUN addgroup -g 70 -S postgres && adduser -u 70 -S -D -G postgres -H -s /bin/sh postgres \
 && mkdir -p /run/postgresql /var/lib/postgresql/data \
 && chown postgres:postgres /run/postgresql /var/lib/postgresql/data
COPY --from=build /out/tesea /tesea
COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh
# GOMAXPROCS=1: single container quota is 1.05 cores; Go
# defaulting to host CPUs (6) only adds scheduler/GC
# contention. PG shares the quota (the headroom above
# 1 core is mainly for PG alongside the Go process).
ENV GOMAXPROCS=1 TESEA_DATA_DIR=/data/app \
    TESEA_DATABASE_URL=postgres://tesea@localhost:5432/tesea?sslmode=disable \
    PGDATA=/data/pgdata
VOLUME ["/data"]
EXPOSE 8220 8240 8320 8360
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s \
    CMD ["/tesea", "healthcheck"]
ENTRYPOINT ["/entrypoint.sh"]
