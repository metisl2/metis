#!/usr/bin/env bash
set -euo pipefail

target=$1
image=$2
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
network=(--mount "type=bind,src=$root/spec/genesis,dst=/network,readonly")
[[ $(docker image inspect --format '{{.Config.User}}' "$image") == 10001:10001 ]]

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

if [[ $target != metis-node ]]; then
  scratch=$(mktemp -d)
  container=$(docker create "$image")
  docker export "$container" | tar -tf - > "$scratch/files"
  awk -F/ -v executable="$target" '
    $1 == "usr" && $2 == "local" && $3 == "bin" && NF == 4 && $4 != "" {
      if ($4 != executable) {print "Unexpected executable: " $0; bad = 1}
      else binary = 1
    }
    /(^|\/)(node|nodejs|npm|pnpm|node_modules)(\/|$)|^opt\/metis\/(tools|sdk)\// {
      print "Unexpected runtime dependency: " $0; bad = 1
    }
    /^etc\/ssl\/certs\/ca-certificates.crt$/ {ca = 1}
    /^opt\/metis\/contracts\/out\// {abi = 1}
    /^data\/$/ {data = 1}
    /^home\/metis\/$/ {home = 1}
    END {
      if (!(binary && ca && abi && data && home)) print "Image is missing its executable, CA certificates, contract artifacts, /data, or /home/metis"
      exit (bad || !(binary && ca && abi && data && home))
    }' "$scratch/files"
  docker rm "$container" >/dev/null
  container=
fi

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
    flags=(--datadir /data/node --history.mode archive --network /network --listen /ip4/127.0.0.1/udp/0/quic-v1)
    docker run --rm --network none "${network[@]}" "${data[@]}" "$image" init --network /network --datadir /data/node
    docker run --rm --network none "${network[@]}" "${data[@]}" "$image" db verify --network /network --datadir /data/node
    for command in signed finalized safe; do
      docker run --rm --network none "$image" replay "$command" --help >/dev/null
    done
    for attempt in start restart; do
      container=$(docker run -d --network none "${network[@]}" "${data[@]}" "$image" run "${flags[@]}")
      status=$(await_container metis-node status --datadir /data/node)
      if [[ $attempt == start ]]; then
        peer=$(jq -er '.PeerID | select(length > 0)' <<< "$status")
        flags=(--datadir /data/node)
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
  metis-da)
    volume=$(docker volume create)
    data=(--mount "type=volume,src=$volume,dst=/data")
    route=$scratch/route.json
    jq '{Network: .Instance, Instance: .Instance}' "$root/spec/genesis/manifest.json" > "$route"
    chmod a+r "$route"
    for command in builder archive; do
      flags=(--archive /data/prepared --listen 0.0.0.0:8080)
      if [[ $command == builder ]]; then
        operation=run
        flags+=(--node http://127.0.0.1:1 --route /route.json --network /network --max-collect-duration 2s)
      else
        operation=serve
      fi
      container=$(docker run -d --publish 127.0.0.1::8080 "${network[@]}" "${data[@]}" \
        --mount "type=bind,src=$route,dst=/route.json,readonly" "$image" \
        "$command" "$operation" "${flags[@]}")
      url="http://$(docker port "$container" 8080/tcp)/batches"
      deadline=$((SECONDS + 30))
      until result=$(curl -fsS --max-time 2 "$url" 2>/dev/null); do
        [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]] || exit 1
        (( SECONDS < deadline )) || exit 1
        sleep 0.2
      done
      jq -e 'has("IDs") and (.IDs | length == 0)' <<< "$result" >/dev/null
      stop_container
    done
    vector=$root/spec/testvectors/checkpoint-history/minimal/window
    cpflags=(--checkpoint-id "$(jq -er .historicalID "$vector/result.json")" \
      --ethereum-genesis-hash "$(jq -er .genesis "$vector/source/authority.json")" --history-version 1 \
      --preset minimal --registration /vector/historical-registration.json)
    replay=(docker run --rm --network none --mount "type=bind,src=$vector,dst=/vector,readonly" "$image" settlement checkpoint)
    result=$("${replay[@]}" verify "${cpflags[@]}" /vector/historical-opening.json)
    [[ $result == "$(jq -er .anchor "$vector/result.json")" ]]
    printf '%s\n' "$result"
    code=0
    result=$("${replay[@]}" verify-accepted "${cpflags[@]}" --route /missing-route.json --accepted-id "${cpflags[1]}" --accepted-evidence /vector/historical-opening.json 2>&1) || code=$?
    [[ $code == 1 && $result == *"open /missing-route.json: no such file"* ]]
    code=0
    result=$(docker run --rm --network none "${network[@]}" "$image" settlement verify-registration \
      --network /network --work /vector --checkpoint-id "${cpflags[1]}" --accepted-id "${cpflags[1]}" 2>&1) || code=$?
    [[ $code == 1 && $result == *"open /vector/route.json: no such file"* ]]
    ;;
  metis-executor)
    docker run --rm --network none "$image" run --help >/dev/null
    docker run --rm --network none "$image" proof open --help >/dev/null
    volume=$(docker volume create)
    data=(--mount "type=volume,src=$volume,dst=/data")
    cat > "$scratch/service.json" <<'EOF'
{"Proof":{"Database":"/data/index","Inbox":"/data/inbox","StatusFile":"/data/status.json",
  "Network":"/network","Contracts":"contracts/out","RPC":"http://127.0.0.1:1",
  "Store":{"Region":"us-east-1","Bucket":"smoke-origin"}}}
EOF
    container=$(docker run -d --network none -e AWS_EC2_METADATA_DISABLED=true "${network[@]}" "${data[@]}" \
      --mount "type=bind,src=$scratch/service.json,dst=/service.json,readonly" "$image" \
      run --config /service.json --interval 1m)
    deadline=$((SECONDS + 30))
    until docker cp "$container:/data/status.json" "$scratch/status.json" >/dev/null 2>&1 &&
      jq -e '(.lastError // "") | contains("connection refused")' "$scratch/status.json" >/dev/null; do
      [[ $(docker inspect --format '{{.State.Running}}' "$container") == true ]] || exit 1
      (( SECONDS < deadline )) || exit 1
      sleep 0.2
    done
    stop_container
    ;;
  *)
    echo "Unknown image target: $target" >&2
    exit 1
    ;;
esac

echo "$target container checks passed"
