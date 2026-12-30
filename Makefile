LINT := .local/bin/golangci-lint

.PHONY: bootstrap bootstrap-go bootstrap-rust bootstrap-nextest bootstrap-js bootstrap-contracts
.PHONY: build build-go build-rust contracts-build
.PHONY: lint lint-go lint-rust lint-js lint-contracts
.PHONY: test test-go test-rust test-js test-contracts test-bridge-browser
.PHONY: check check-cli check-docker check-go-fixtures check-blob check-blob-go check-blob-rust check-blob-solidity check-replay
.PHONY: metis-key-build metis-node-build devnet-fixture-build core-devnet-up core-devnet-down integration-check
.PHONY: recovery-check check-operator-rotation check-network-isolation test-go-recovery-race

bootstrap: bootstrap-rust bootstrap-nextest bootstrap-js bootstrap-go bootstrap-contracts

bootstrap-go:
	GOBIN="$(CURDIR)/.local/bin" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest

bootstrap-rust:
	rustup update stable --no-self-update
	cargo fetch --locked

bootstrap-nextest:
	cargo install --root "$(CURDIR)/.local" --locked --version "=$$(cat tools/nextest.version)" cargo-nextest

bootstrap-js:
	pnpm install --frozen-lockfile

bootstrap-contracts:
	cd contracts && forge soldeer install --config-location foundry

build: contracts-build build-go build-rust

GO_CLI := metis-node metis-da metis-executor metis-key

build-go:
	go build -o build/ $(addprefix ./cmd/,$(GO_CLI))
	go build ./...

build-rust:
	cargo build --workspace --locked

contracts-build:
	forge build --root contracts

lint: lint-js lint-go lint-rust lint-contracts

lint-go:
	$(LINT) fmt --diff
	$(LINT) run

lint-rust:
	cargo fmt --all --check
	cargo clippy --workspace --all-targets --locked -- -D warnings

lint-js:
	pnpm --filter @metisl2/sdk run typecheck
	pnpm run lint
	pnpm run fmt:check

lint-contracts:
	forge fmt --check --root contracts

test: test-js test-bridge-browser integration-check test-go test-rust test-contracts

test-go: contracts-build
	bash tools/executor/kms.sh go test -timeout=45m ./...

test-rust:
	cargo test --workspace --locked

test-js: contracts-build
	pnpm -r --filter '!@metisl2/integration' run test

test-bridge-browser:
	pnpm --dir bridge-spa build
	pnpm --dir bridge-spa exec playwright install chromium
	pnpm --dir bridge-spa browser-test

test-contracts: contracts-build
	forge test --root contracts

check: build lint test check-go-fixtures check-blob check-replay check-cli

check-go-fixtures:
	bash tools/go-fixtures.sh

check-cli: contracts-build build-go
	node tools/cli/check.mjs

check-docker:
	bash tools/docker/release-tags-test.sh
	set -e; for image in metis-node metis-da metis-executor; do \
		docker build --load --target "$$image" --tag "$$image:docker-check" .; \
		bash tools/docker/check.sh "$$image" "$$image:docker-check"; \
	done

check-blob: check-blob-go check-blob-solidity check-blob-rust

check-blob-go: contracts-build
	go test -count=1 ./da
	node tools/run-go-tests.mjs ./node TestMaximumEvidenceRecord

check-blob-rust:
	cargo test --locked -p metis-da-blob

check-blob-solidity: contracts-build
	forge test --match-contract BatchManifestTest --root contracts

check-replay: contracts-build check-blob-go check-blob-rust
	bash tools/nextest.sh --check
	go test -count=1 ./tools/replay
	bash tools/replay/archive.sh normal
	bash tools/replay/archive.sh consensus
	bash tools/replay/archive.sh source
	bash tools/replay/archive.sh gloas
	bash tools/replay/archive.sh distributed
	bash tools/replay/archive.sh funds
	bash tools/l1/check-source-history.sh
	bash tools/replay/witness.sh
	node --test tools/replay/check-selection.mjs
	bash tools/replay/queue.sh
	bash tools/replay/minbond.sh

metis-key-build:
	go build -o build/metis-key ./cmd/metis-key

metis-node-build: contracts-build
	go build -o build/metis-node ./cmd/metis-node

devnet-fixture-build: metis-node-build
	go build -o build/metis-devnet ./tools/devnet/command
	go test -c -o build/metis-auction-peer ./internal/noderun

core-devnet-up: devnet-fixture-build
	node tools/devnet/network.mjs start

core-devnet-down:
	node tools/devnet/network.mjs stop

integration-check: devnet-fixture-build
	node integration/devnet/check.mjs
	node integration/devnet/public-check.mjs
	node integration/devnet/auction-check.mjs
	node integration/devnet/background-check.mjs
	node integration/devnet/funds-check.mjs
	node integration/devnet/wallet-check.mjs
	node integration/devnet/node-recovery.mjs

recovery-check: check-operator-rotation check-network-isolation test-go-recovery-race

check-operator-rotation: devnet-fixture-build
	node integration/devnet/rotation-check.mjs

check-network-isolation: devnet-fixture-build
	node integration/devnet/network-isolation.mjs

test-go-recovery-race: contracts-build
	go test -race -count=1 -v ./signer -run '^TestInterruptedBid$$'
	go test -race -count=1 -v ./node -run '^Test(InterruptedCommit|InterruptedConsensusOnlyInstall|InterruptedRecovery|PreparedDeliveryRestart|RecoveryConflictsWithDurableJudgment|SourceInstallRecovery|CommonHeadRPCVisibility|ConcurrentCommonHeadRPC)$$'
	go test -race -count=1 -v ./internal/noderun -run '^Test(CrossNetworkHistory|PublicHistorySources)$$'

.PHONY: bridge-devnet-build bridge-devnet-up bridge-devnet-down bridge-devnet-status bridge-devnet-fund
bridge-devnet-build: devnet-fixture-build
	pnpm --filter @metisl2/bridge-spa build

bridge-devnet-up: bridge-devnet-build
	bash tools/devnet/bridge.sh up

bridge-devnet-down:
	bash tools/devnet/bridge.sh down

bridge-devnet-status:
	bash tools/devnet/bridge.sh status "$(MESSAGE_ID)"

bridge-devnet-fund:
	bash tools/devnet/bridge.sh fund "$(ADDRESS)"
