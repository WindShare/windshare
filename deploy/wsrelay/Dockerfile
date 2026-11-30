FROM rust:1-alpine AS build
RUN apk add --no-cache musl-dev gcc cmake make ca-certificates
WORKDIR /src
COPY relay-rust ./relay-rust
ARG TARGETARCH
ARG WINDSHARE_BUILD_RELEASE=""
ARG WINDSHARE_BUILD_COMMIT=""
ARG WINDSHARE_BUILD_DIRTY=""
# Persist Cargo's crate registry and compiled dependency artifacts across
# builds, using a nested target directory so Cargo writes CACHEDIR.TAG and
# `cargo clean --workspace` always refreshes local crates (including from
# deterministic zero-timestamp source archives) without rebuilding external deps.
RUN --mount=type=cache,id=wsrelay-cargo-registry,target=/usr/local/cargo/registry,sharing=locked \
    --mount=type=cache,id=wsrelay-cargo-target-${TARGETARCH},target=/build,sharing=locked \
    if [ -d /build/target ]; then \
        cargo clean --manifest-path relay-rust/Cargo.toml --locked --release --workspace --target-dir /build/target; \
    fi \
    && WINDSHARE_BUILD_RELEASE="${WINDSHARE_BUILD_RELEASE}" \
       WINDSHARE_BUILD_COMMIT="${WINDSHARE_BUILD_COMMIT}" \
       WINDSHARE_BUILD_DIRTY="${WINDSHARE_BUILD_DIRTY}" \
       cargo build --manifest-path relay-rust/Cargo.toml --locked --release \
       --package windshare-relay-native --bin relay-native --target-dir /build/target \
    && install -D -m 0755 /build/target/release/relay-native /out/wsrelay \
    && mkdir -p /state && chown 65532:65532 /state

FROM scratch
COPY --from=build /out/wsrelay /wsrelay
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build --chown=65532:65532 /state /state
COPY --chown=65532:65532 deploy/wsrelay/node.example.json /state/node.json
USER 65532:65532
EXPOSE 8484/tcp 3478/udp
VOLUME ["/state"]
ENTRYPOINT ["/wsrelay"]
CMD ["--config", "/state/node.json"]
