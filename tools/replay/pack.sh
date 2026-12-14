#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 ]]; then
  echo "usage: bash tools/replay/pack.sh SOURCE_DIR OUTPUT.tar.gz" >&2
  exit 2
fi

# Keep entry names relative to the export root, without a leading ./.
archive=$(mktemp)
trap 'rm -f "$archive"' EXIT
(
  cd -- "$1"
  export LC_ALL=C COPYFILE_DISABLE=1
  shopt -s dotglob nullglob
  tar --format=ustar --no-xattrs --exclude='._*' --exclude='.DS_Store' -czf - -- *
) > "$archive"
mv -- "$archive" "$2"
