# Source within a local acceptance run and call m7_stop_store in its cleanup.
m7_store_id=
m7_stop_store() {
  if [[ -n $m7_store_id ]]; then docker stop "$m7_store_id" >/dev/null; fi
  m7_store_id=
}
m7_start_store() {
  m7_store_id=$(docker run --rm -d -e SERVICES=s3 -p 127.0.0.1::4566 ghcr.io/islishude/rustack:v0.0.2) || return 1
  M7_ORIGIN=http://$(docker port "$m7_store_id" 4566/tcp) || return 1
  export M7_ORIGIN
  curl -fsS --retry 10 --retry-connrefused --retry-delay 1 "$M7_ORIGIN/_health/ready" >/dev/null || return 1
  aws --endpoint-url "$M7_ORIGIN" s3api create-bucket --bucket "$M7_BUCKET" >/dev/null || return 1
  # Only the local acceptance bucket serves public GET requests.
  aws --endpoint-url "$M7_ORIGIN" s3api put-bucket-policy --bucket "$M7_BUCKET" \
    --policy "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Principal\":\"*\",\"Action\":\"s3:GetObject\",\"Resource\":\"arn:aws:s3:::$M7_BUCKET/*\"}]}" || return 1
}
export AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=us-east-1
unset AWS_SESSION_TOKEN AWS_PROFILE
export M7_BUCKET=metis-m7-data
if ! m7_start_store; then
  m7_stop_store
  return 1
fi
