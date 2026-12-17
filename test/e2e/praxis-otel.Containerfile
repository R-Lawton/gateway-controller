# syntax=docker/dockerfile:1

# Build the same Praxis v0.8.0 source used by the pinned runtime, with its
# optional OpenTelemetry exporter compiled in. The commit is the v0.8.0 tag.
FROM rust:1.96-alpine3.24 AS builder

ENV RUSTFLAGS="-C target-feature=-crt-static"
RUN apk add --no-cache ca-certificates git musl-dev pkgconf cmake make g++ openssl-dev

WORKDIR /src
RUN git init \
    && git remote add origin https://github.com/praxis-proxy/praxis.git \
    && git fetch --depth=1 origin c3d2ae3628cf3167780e58c5e8b38580d0241399 \
    && git checkout --detach FETCH_HEAD

RUN --mount=type=cache,id=praxis-otel-registry,target=/usr/local/cargo/registry,sharing=locked \
    --mount=type=cache,id=praxis-otel-target,target=/src/target,sharing=locked \
    cargo build --release --locked -p praxis-proxy --features otel \
    && cp target/release/praxis /usr/local/bin/praxis

FROM alpine:3.24

LABEL org.opencontainers.image.source="https://github.com/praxis-proxy/praxis" \
    org.opencontainers.image.description="Praxis v0.8.0 with OpenTelemetry enabled for gateway-controller e2e tests" \
    org.opencontainers.image.licenses="Apache-2.0" \
    org.opencontainers.image.revision="c3d2ae3628cf3167780e58c5e8b38580d0241399"

RUN apk add --no-cache ca-certificates libcrypto3 libssl3 libgcc \
    && addgroup -S praxis \
    && adduser -S -G praxis -h /nonexistent -s /sbin/nologin praxis

COPY --from=builder --chown=root:root --chmod=0555 \
    /usr/local/bin/praxis /usr/local/bin/praxis

USER praxis:praxis
ENTRYPOINT ["praxis"]
