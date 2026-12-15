#!/usr/bin/env bash
set -euo pipefail

id=$(docker run -d --rm -e SERVICES=kms,s3,sts -p 127.0.0.1::4566 ghcr.io/islishude/rustack:v0.0.2)
trap 'docker stop "$id" >/dev/null' EXIT
endpoint=http://$(docker port "$id" 4566/tcp)
curl --fail --silent --show-error --retry 10 --retry-connrefused --retry-delay 1 --max-time 3 "$endpoint/_health/ready" >/dev/null
if [ "$#" -eq 0 ]; then
  set -- go test -count=1 ./internal/signing ./internal/dapublisher ./internal/noderun ./cmd/metis-key ./internal/executorrun -run 'KMS|WinningPublicationVersionAfterRestart|NativeKeyCommands|AWSDefaultCredentials'
fi
METIS_RUSTACK_KMS="$endpoint" "$@"
