#!/usr/bin/env bash
set -euo pipefail

target=$1
image=$2
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
network=(--mount "type=bind,src=$root/spec/genesis,dst=/network,readonly")
if [[ $target == metis-node ]]; then
  [[ $(docker image inspect --format '{{.Config.User}}' "$image") == 10001:10001 ]]
else
  uid=$(docker run --rm --network none --entrypoint id "$image" -u)
  [[ $uid =~ ^[1-9][0-9]*$ ]]
fi

volume=
container=
scratch=
cleanup() {
  if [[ -n $container ]]; then
    docker logs "$container" >&2 || true
    docker rm -f "$container" >/dev/null || true
  fi
  if [[ -n $volume ]]; then
    docker volume rm "$volume" >/dev/null || true
  fi
  if [[ -n $scratch ]]; then
    rm -r "$scratch"
  fi
}
trap cleanup EXIT

await_container() {
  local deadline=$((SECONDS + 30))
  local output
  until output=$(docker exec "$container" "$@" 2>/dev/null); do
    [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]] || return 1
    (( SECONDS < deadline )) || return 1
    sleep 0.2
  done
  printf '%s\n' "$output"
}

stop_container() {
  docker stop --timeout 20 "$container" >/dev/null
  [[ $(docker inspect --format '{{.State.ExitCode}}' "$container") == 0 ]]
  docker rm "$container" >/dev/null
  container=
}

case "$target" in
  metis-node)
    revision=$(git -C "$root" rev-parse HEAD)
    version=$(docker run --rm --network none "$image" version)
    if [[ $version != "metis-node v"*" (commit $revision)" ]]; then
      printf 'Expected metis-node version for commit %s, got %s\n' "$revision" "$version" >&2
      exit 1
    fi
    printf '%s\n' "$version"
    volume=$(docker volume create)
    data=(--mount "type=volume,src=$volume,dst=/data")
    flags=(--dir /data/node --history.mode archive --network /network --listen /ip4/127.0.0.1/udp/0/quic-v1)
    for attempt in start restart; do
      container=$(docker run -d --network none "${network[@]}" "${data[@]}" "$image" run "${flags[@]}")
      status=$(await_container metis-node status --dir /data/node)
      if [[ $attempt == start ]]; then
        peer=$(jq -er '.PeerID | select(length > 0)' <<< "$status")
        flags=(--dir /data/node)
      fi
      jq -e --arg peer "$peer" --slurpfile genesis "$root/spec/genesis/commitments.json" '
        .Retention.Mode == "archive" and .PeerID == $peer and .Head.H == 0 and
        .Head.BlockID == $genesis[0].GenesisBlockID and
        .Head.ConsensusRoot == $genesis[0].ConsensusStateRoot and
        .Head.ExecutionHash == $genesis[0].ExecutionBlockHash and
        .Head.ExecutionRoot == $genesis[0].ExecutionStateRoot
      ' <<< "$status" >/dev/null
      stop_container
      echo "Verified Genesis identity and commitments on $attempt"
    done
    ;;
  metis-submitter)
    volume=$(docker volume create)
    data=(--mount "type=volume,src=$volume,dst=/data")
    scratch=$(mktemp -d)
    route=$scratch/route.json
    jq '{Network: .Instance, Instance: .Instance}' "$root/spec/genesis/manifest.json" > "$route"
    chmod a+r "$route"
    for command in follow serve; do
      flags=(--archive /data/prepared --listen 127.0.0.1:8080)
      if [[ $command == follow ]]; then
        flags+=(--node http://127.0.0.1:1 --route /route.json --network /network)
      fi
      container=$(docker run -d --network none "${network[@]}" "${data[@]}" \
        --mount "type=bind,src=$route,dst=/route.json,readonly" "$image" \
        "$command" "${flags[@]}")
      await_container node --input-type=module -e '
        const response = await fetch("http://127.0.0.1:8080/batches");
        if (!response.ok || (await response.json()).IDs?.length !== 0) process.exit(1);
      ' >/dev/null
      stop_container
    done
    docker run --rm --network none --entrypoint node "$image" --input-type=module -e '
      import assert from "node:assert/strict";
      import { execFileSync } from "node:child_process";
      import { requestAcceptedFinalityEvidence } from "./tools/da/accepted.mjs";
      import { goCommand } from "./tools/go-command.mjs";
      assert.equal(typeof requestAcceptedFinalityEvidence, "function");
      assert.match(execFileSync(...goCommand(process.env.METIS_REPLAY_BIN, "./cmd/metis-replay", [
        "import", "--help",
      ]), { encoding: "utf8" }), /metis-replay import/);
      await assert.rejects(import("./tools/da/derive.mjs"), /usage: derive\.mjs/);
    '
    ;;
  metis-replay)
    for command in da files l1-history import; do
      docker run --rm --network none "$image" "$command" --help >/dev/null
    done
    ;;
  metis-executor)
    docker run --rm --network none "$image" serve --help >/dev/null
    docker run --rm --network none --entrypoint node "$image" --input-type=module -e '
      import assert from "node:assert/strict";
      await assert.rejects(import("./tools/bridge/stage-root.mjs"), /usage: stage-root\.mjs/);
      process.argv[2] = "/missing-route.json";
      await assert.rejects(import("./tools/bridge/check-frozen-route.mjs"), {
        code: "ENOENT", path: "/missing-route.json",
      });
    '
    ;;
  *)
    echo "Unknown image target: $target" >&2
    exit 1
    ;;
esac

if [[ $target != metis-node ]]; then
  vector=$root/spec/testvectors/checkpoint-history/window
  result=$(docker run --rm --network none --entrypoint node \
    --mount "type=bind,src=$vector,dst=/vector,readonly" "$image" --input-type=module -e '
      import assert from "node:assert/strict";
      import { execFileSync, spawnSync } from "node:child_process";
      import { checkpointRecoveryCommand, goCommand } from "./tools/go-command.mjs";
      assert.ok(process.env.METIS_CHECKPOINT_RECOVERY_BIN);
      const [checkpoint, ...flags] = process.argv.slice(1);
      const opening = "/vector/historical-opening.json";
      process.stdout.write(execFileSync(...checkpointRecoveryCommand(["verify", "--id", checkpoint, ...flags, opening])));
      const accepted = spawnSync(...checkpointRecoveryCommand([
        "verify-accepted", "--id", checkpoint, ...flags, "/missing-route.json", checkpoint, opening,
      ]), { encoding: "utf8" });
      assert.equal(accepted.status, 1, accepted.stderr);
      assert.match(accepted.stderr, /open \/missing-route\.json: no such file/);
      if (process.env.METIS_EXECUTOR_BIN) {
        const registration = spawnSync(...goCommand(process.env.METIS_EXECUTOR_BIN, "./cmd/metis-executor", [
          "verify-registration", "--work", "/vector", "--checkpoint", checkpoint,
        ]), { encoding: "utf8" });
        assert.equal(registration.status, 1, registration.stderr);
        assert.match(registration.stderr, /open \/vector\/route\.json: no such file/);
      }
    ' "$(jq -er .historicalID "$vector/result.json")" --gloas-epoch 6 \
    --registration /vector/historical-registration.json)
  [[ $result == "$(jq -er .anchor "$vector/result.json")" ]]
  printf '%s\n' "$result"
fi

echo "$target container checks passed"
