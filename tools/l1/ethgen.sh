# Source from the repository root only when generating a new network.
ethgen_version=v0.0.5
generator=${ETHGEN:-"$PWD/.local/bin/ethgen-$ethgen_version/ethgen"}
if [[ -z ${ETHGEN:-} && ! -x "$generator" ]]; then
  mkdir -p "${generator%/*}"
  GOBIN="${generator%/*}" go install "github.com/islishude/eth-genesis-generator/cmd/ethgen@$ethgen_version"
fi
