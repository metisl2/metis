# Start and stop a fresh standalone node before installing offline replay inputs.
prepare_standalone_node() (
  local node=$1 dir=$2 network=$3 mode=$4 admin pid status
  admin=$(node --input-type=module -e 'import {createServer} from "node:net";const s=createServer();s.listen(0,"127.0.0.1",()=>{console.log(s.address().port);s.close()})')
  # Status uses the Admin API. Deep worktrees can exceed the Unix socket path limit.
  "$node" run --ipcdisable --history.mode "$mode" --datadir "$dir" --network "$network" \
    --listen /ip4/127.0.0.1/udp/0/quic-v1 --admin-port "$admin" > "$dir.log" 2>&1 &
  pid=$!
  trap 'kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true' EXIT
  local deadline=$((SECONDS + 30))
  until status=$("$node" status --datadir "$dir" 2>/dev/null); do
    if ! kill -0 "$pid" || ((SECONDS >= deadline)); then
      cat "$dir.log" >&2
      return 1
    fi
    sleep 0.1
  done
  kill -TERM "$pid"
  wait "$pid"
  trap - EXIT
  printf '%s\n' "$status"
)
