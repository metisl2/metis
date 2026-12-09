# syntax=docker/dockerfile:1

FROM golang:1.27.4-trixie AS go-build
WORKDIR /src
ENV CGO_ENABLED=1 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
RUN --mount=type=bind,target=/src \
    --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    test -d .git \
    && go build -mod=readonly -trimpath -buildvcs=true -o /out/ \
    ./cmd/metis-node ./cmd/metis-submitter ./cmd/metis-replay ./cmd/metis-executor \
    && mkdir -p /runtime/data /service-home

FROM ghcr.io/foundry-rs/foundry:v1.10.1 AS contracts
WORKDIR /home/foundry
COPY --chown=foundry:foundry contracts/ contracts/
WORKDIR /home/foundry/contracts
RUN cp soldeer.lock /tmp/soldeer.lock \
    && forge soldeer install --config-location foundry \
    && cmp soldeer.lock /tmp/soldeer.lock \
    && forge build --skip test

FROM gcr.io/distroless/base-debian13 AS runtime
WORKDIR /opt/metis
COPY --from=go-build --chown=10001:10001 /runtime/ /
COPY --from=contracts /home/foundry/contracts/out/ contracts/out/
USER 10001:10001

FROM runtime AS metis-node
COPY --from=go-build /out/metis-node /usr/local/bin/metis-node
ENTRYPOINT ["/usr/local/bin/metis-node"]
CMD ["--help"]

FROM runtime AS service
COPY --from=go-build --chown=10001:10001 /service-home/ /home/metis/
ENV HOME=/home/metis

FROM service AS metis-submitter
COPY --from=go-build /out/metis-submitter /usr/local/bin/metis-submitter
ENTRYPOINT ["/usr/local/bin/metis-submitter"]
CMD ["--help"]

FROM service AS metis-replay
COPY --from=go-build /out/metis-replay /usr/local/bin/metis-replay
ENTRYPOINT ["/usr/local/bin/metis-replay"]
CMD ["--help"]

FROM service AS metis-executor
COPY --from=go-build /out/metis-executor /usr/local/bin/metis-executor
ENTRYPOINT ["/usr/local/bin/metis-executor"]
CMD ["--help"]
