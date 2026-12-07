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
        ./cmd/metis-node ./cmd/metis-submitter ./cmd/metis-replay ./cmd/metis-executor ./cmd/metis-checkpoint-recovery \
    && mkdir -p /runtime/data

FROM ghcr.io/foundry-rs/foundry:v1.10.1 AS contracts
WORKDIR /home/foundry
COPY --chown=foundry:foundry contracts/ contracts/
WORKDIR /home/foundry/contracts
RUN cp soldeer.lock /tmp/soldeer.lock \
    && forge soldeer install --config-location foundry \
    && cmp soldeer.lock /tmp/soldeer.lock \
    && forge build --skip test

FROM node:26-trixie-slim AS javascript
WORKDIR /app
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY sdk/package.json sdk/
COPY tools/package.json tools/
RUN --mount=type=cache,target=/pnpm/store \
    npm install --global "pnpm@$(node -p 'require("./package.json").devEngines.packageManager.version')" \
    && pnpm --filter @metisl2/tools... install --prod --frozen-lockfile --store-dir /pnpm/store
COPY sdk/*.ts sdk/
COPY tools/go-command.mjs tools/
COPY tools/da/protocol-json.mjs tools/da/accepted.mjs tools/da/accepted-layout.mjs tools/da/

FROM gcr.io/distroless/base-debian13 AS metis-node
WORKDIR /opt/metis
COPY --from=go-build --chown=10001:10001 /runtime/ /
COPY --from=go-build /out/metis-node /usr/local/bin/metis-node
COPY --from=contracts /home/foundry/contracts/out/ contracts/out/
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/metis-node"]
CMD ["--help"]

FROM node:26-trixie-slim AS service
WORKDIR /opt/metis
RUN useradd --uid 10001 --create-home metis && install -d -o metis /data
COPY --from=go-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=go-build /out/metis-checkpoint-recovery /usr/local/bin/metis-checkpoint-recovery
COPY --from=contracts /home/foundry/contracts/out/ contracts/out/
COPY --from=javascript /app/ ./
ENV METIS_CHECKPOINT_RECOVERY_BIN=/usr/local/bin/metis-checkpoint-recovery
USER metis

FROM service AS metis-submitter
COPY --from=go-build /out/metis-submitter /usr/local/bin/metis-submitter
COPY --from=go-build /out/metis-replay /usr/local/bin/metis-replay
COPY tools/da/derive.mjs tools/da/publication-cover.mjs tools/da/
ENV METIS_REPLAY_BIN=/usr/local/bin/metis-replay
ENTRYPOINT ["/usr/local/bin/metis-submitter"]
CMD ["--help"]

FROM service AS metis-replay
COPY --from=go-build /out/metis-replay /usr/local/bin/metis-replay
ENTRYPOINT ["/usr/local/bin/metis-replay"]
CMD ["--help"]

FROM service AS metis-executor
COPY --from=go-build /out/metis-executor /usr/local/bin/metis-executor
COPY tools/bridge/check-frozen-route.mjs tools/bridge/stage-root.mjs tools/bridge/
COPY tools/genesis/registration-task.mjs tools/genesis/
ENV METIS_EXECUTOR_BIN=/usr/local/bin/metis-executor
ENTRYPOINT ["/usr/local/bin/metis-executor"]
CMD ["--help"]
