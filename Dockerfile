# syntax=docker/dockerfile:1
# Hanzo KV — built from the source in this repo.
#
# There is no upstream base image. The tree here IS the server, and its Makefile
# already names the binaries kv-* (src/Makefile: ENGINE_NAME=kv), so compiling it
# produces exactly what we ship. Pulling a prebuilt image and renaming its files
# would mean the artifact came from somewhere we do not control.
ARG GO_VERSION=1.27
# Alpine 3.22+ ships OpenSSL 3.5+ with native FIPS 203 ML-KEM-1024 and FIPS 204 ML-DSA-65
# required for Pure-PQ TLS 1.3 client connections and replica-to-primary replication.
ARG ALPINE_VERSION=3.22

# Stage 1: Build native Go hanzo-kv-ha supervisor (Quasar HA + strict PQ ZAP gateway)
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS kvha-builder
ARG TARGETOS=linux
ARG TARGETARCH
ENV GOTOOLCHAIN=auto
ENV GOPROXY=https://proxy.golang.org,direct
ENV GOFLAGS=-modcacherw
RUN apk add --no-cache ca-certificates git
WORKDIR /src/cmd/kvha
COPY cmd/kvha/ ./
RUN --mount=type=secret,id=gh_token \
    if [ -s /run/secrets/gh_token ]; then \
      export GIT_CONFIG_COUNT=1 \
             GIT_CONFIG_KEY_0="url.https://x-access-token:$(cat /run/secrets/gh_token)@github.com/.insteadOf" \
             GIT_CONFIG_VALUE_0="https://github.com/"; \
    fi; \
    go mod download && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/hanzo-kv-ha . && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go test -mod=readonly -trimpath -c -o /out/zap-interop zap_module_interop_test.go && \
    rm -rf /go/pkg/mod

# Stage 2: Build Hanzo KV C server and native ZAP module
FROM alpine:${ALPINE_VERSION} AS build

RUN apk add --no-cache \
      build-base \
      linux-headers \
      openssl-dev \
      pkgconfig \
      git

WORKDIR /src
COPY . .

# `make` descends into src/, which emits kv-server, kv-cli and kv-benchmark;
# kv-sentinel, kv-check-aof and kv-check-rdb install as symlinks to kv-server.
# Also build and install the native ZAP module to /usr/lib/kv/modules/zap.so.
RUN make -j"$(nproc)" BUILD_TLS=yes OPTIMIZATION="-O2" PREFIX=/usr/local install \
 && make -C modules/zap \
 && mkdir -p /usr/lib/kv/modules \
 && install -m 0755 modules/zap/zap.so /usr/lib/kv/modules/zap.so

# Exercise the installed server, module and gateway on the target architecture
# with ephemeral test identities. The harness stays out of the runtime image.
RUN --network=none --mount=type=bind,from=kvha-builder,source=/out,target=/verify,ro \
    KV_TEST_SERVER=/usr/local/bin/kv-server KV_TEST_MODULE=/usr/lib/kv/modules/zap.so \
    KV_TEST_GATEWAY=/verify/hanzo-kv-ha /verify/zap-interop -test.run '^TestNativeZAPModulePurePQmTLS$' -test.v

FROM alpine:${ALPINE_VERSION}

LABEL maintainer="dev@hanzo.ai"
LABEL org.opencontainers.image.title="Hanzo KV"
LABEL org.opencontainers.image.source="https://github.com/hanzoai/kv"
LABEL org.opencontainers.image.description="Hanzo KV - High-performance key-value store"
LABEL org.opencontainers.image.vendor="Hanzo AI"

RUN apk add --no-cache libssl3 libcrypto3 \
 && addgroup -S hanzo && adduser -S -G hanzo hanzo \
 && mkdir -p /data && chown hanzo:hanzo /data

# The whole directory, so the symlinks to kv-server arrive as symlinks.
COPY --from=build /usr/local/bin/ /usr/local/bin/
COPY --from=build /usr/lib/kv/modules/zap.so /usr/lib/kv/modules/zap.so

# Keep the pinned notices with their SPDX records and fail if one is missing.
COPY --from=build /src/COPYING /src/REUSE.toml /usr/share/licenses/kv/
COPY --from=build /src/LICENSES/ /usr/share/licenses/kv/LICENSES/
COPY --from=build /src/deps/COPYING /src/deps/REUSE.toml /usr/share/licenses/kv/deps/
COPY --from=build /src/deps/fpconv/LICENSE.txt /usr/share/licenses/kv/deps/fpconv/
COPY --from=build /src/deps/gtest-parallel/LICENSE /usr/share/licenses/kv/deps/gtest-parallel/
COPY --from=build /src/deps/hdr_histogram/COPYING.txt /src/deps/hdr_histogram/LICENSE.txt /usr/share/licenses/kv/deps/hdr_histogram/
COPY --from=build /src/deps/jemalloc/COPYING /usr/share/licenses/kv/deps/jemalloc/
COPY --from=build /src/deps/libvalkey/COPYING /usr/share/licenses/kv/deps/libvalkey/
COPY --from=build /src/deps/lua/COPYRIGHT /usr/share/licenses/kv/deps/lua/
COPY --from=build /src/deps/lz4/LICENSE /usr/share/licenses/kv/deps/lz4/

# Native Quasar HA + strict Post-Quantum ZAP supervisor (zero Redis Sentinel).
# Default container ENTRYPOINT is kv-entrypoint.sh (wraps `kvd` with Pure-PQ
# ZAP module auto-load and KV_ZAP_ONLY=true --port 0 support); HA pods invoke `kvha`.
COPY --from=kvha-builder /out/hanzo-kv-ha /usr/local/bin/hanzo-kv-ha
COPY kvha.sh /usr/local/bin/kvha
COPY kv-entrypoint.sh /usr/local/bin/kv-entrypoint.sh

# `kv` is the interactive client, so `docker exec -it <c> kv` opens a shell.
# `kvd` is the daemon, matching luxd / hanzod / zood — the fleet names a
# long-running server <thing>d, and kv-server was the one that did not. The
# original name stays as a symlink so the in-image symlinks that already point
# at it (kv-sentinel, kv-check-aof, kv-check-rdb) keep resolving.
RUN chmod +x /usr/local/bin/hanzo-kv-ha /usr/local/bin/kvha /usr/local/bin/kv-entrypoint.sh \
 && ln -sf /usr/local/bin/kv-cli /usr/local/bin/kv \
 && ln -sf /usr/local/bin/kv-server /usr/local/bin/kvd \
 && ln -sf /usr/local/bin/kv-server /usr/local/bin/hanzo-kv

USER hanzo
WORKDIR /data
VOLUME /data
EXPOSE 6379 8008 9653

HEALTHCHECK --interval=15s --timeout=3s --start-period=10s --retries=3 \
    CMD sh -c 'if [ "${KV_ZAP_ONLY:-}" = "true" ] || [ "${KV_ZAP_ONLY:-}" = "1" ]; then nc -z 127.0.0.1 "${KV_ZAP_PORT:-9653}"; else kv ping | grep -q PONG; fi' || exit 1

ENTRYPOINT ["/usr/local/bin/kv-entrypoint.sh"]
CMD ["--bind", "0.0.0.0", "--dir", "/data", "--maxmemory-policy", "allkeys-lru", "--protected-mode", "no"]
