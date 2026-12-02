#!/usr/bin/env bash
set -euo pipefail

DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"

if [[ ! -x "$DIR/gdrive-panel" ]]; then
  echo "找不到 $DIR/gdrive-panel，请先在项目目录执行: go build -o gdrive-panel ." >&2
  exit 1
fi

exec "$DIR/gdrive-panel"
