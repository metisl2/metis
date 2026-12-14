#!/usr/bin/env bash
# Measure the signed step and the whole history process separately.
set -euo pipefail
test_bin=$(cargo test --release --locked -p metis-execution-stf --test normal --no-run --message-format=json |
  jq -er 'select(.reason=="compiler-artifact" and .target.name=="normal" and .executable!=null) | .executable')
work=$(mktemp -d)
cleanup() {
  if [[ -n ${fixture:-} && -f "$fixture" ]]; then unlink "$fixture"; fi
  rmdir "$work"
}
trap cleanup EXIT
case $(uname -s) in
  Darwin) measure=(/usr/bin/time -l) ;;
  Linux) measure=(/usr/bin/time -v) ;;
  *) echo 'Peak RSS reporting requires Darwin or Linux time' >&2; exit 1 ;;
esac
qualification_bin=$(cargo test --release --locked -p metis-native-state --lib --no-run --message-format=json |
  jq -er 'select(.reason=="compiler-artifact" and .target.name=="metis_native_state" and .executable!=null) | .executable')
"${measure[@]}" "$qualification_bin" qualification::tests::empty_registration --exact --nocapture
for sample in EmptyRegistration MaximumRecoveryNormal FullBlockSystemWork WeightedWinnerGovernance IdentityUpdateLimit; do
  fixture="$work/Test$sample.json.gz"
  cp "spec/testvectors/requests/Test$sample.json.gz" "$fixture"
  METIS_REQUEST_HISTORY_DIR="$work" "${measure[@]}" "$test_bin" request_histories --exact --nocapture
  unlink "$fixture"
done
