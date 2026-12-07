#!/usr/bin/env bash
# Source from a development settlement fixture, using its compose project.
if [[ -z ${METIS_DA_ARCHIVE_CONFIG:-} ]]; then
  if [[ -z ${COMPOSE_PROJECT_NAME:-} ]]; then
    echo "DA fixture requires the L1 compose project name" >&2
    return 1
  fi
  archive_work=$1
  export AWS_ACCESS_KEY_ID=metis-da AWS_SECRET_ACCESS_KEY=metis-da-development AWS_EC2_METADATA_DISABLED=true
  export METIS_DA_ARCHIVE_CONFIG="$(cd "$archive_work" && pwd)/da-archive.json"
  archive_compose=(docker compose -f tools/l1/compose.yaml --profile da)
  if [[ -z $("${archive_compose[@]}" ps --status running -q da-archive) ]]; then
    "${archive_compose[@]}" up -d --no-deps da-archive >&2
  fi
  archive_endpoint="http://$("${archive_compose[@]}" port da-archive 9000)"
  archive_request=(curl -fsS --max-time 3 --aws-sigv4 aws:amz:us-east-1:s3 --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY")
  archive_deadline=$((SECONDS+45))
  until "${archive_request[@]}" "$archive_endpoint/" >/dev/null 2>&1; do
    (( SECONDS < archive_deadline )) || return 1
    sleep 1
  done
  if ! "${archive_request[@]}" -I "$archive_endpoint/replay-da" >/dev/null 2>&1; then
    "${archive_request[@]}" -X PUT "$archive_endpoint/replay-da" >/dev/null
  fi
  jq -n --arg endpoint "$archive_endpoint" '[{Bucket:"replay-da",Region:"us-east-1",Endpoint:$endpoint}]' > "$METIS_DA_ARCHIVE_CONFIG.tmp"
  mv "$METIS_DA_ARCHIVE_CONFIG.tmp" "$METIS_DA_ARCHIVE_CONFIG"
fi
