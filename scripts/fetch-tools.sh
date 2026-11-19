#!/usr/bin/env bash
# fetch-tools.sh: downloads the Prometheus and Alertmanager release binaries
# (no root needed) into .tools/bin, checking each tarball's SHA-256 against
# the release's sha256sums.txt.
set -euo pipefail
PROM_VERSION=${PROM_VERSION:-3.16.0}
AM_VERSION=${AM_VERSION:-0.35.0}
root=$(cd "$(dirname "$0")/.." && pwd)
dest=${TOOLS_DIR:-$root/.tools}
mkdir -p "$dest/bin" "$dest/dl"
fetch() { # name version binaries...
  local name=$1 version=$2; shift 2
  local tgz="$name-$version.linux-amd64.tar.gz"
  local base="https://github.com/prometheus/$name/releases/download/v$version"
  if [[ -x "$dest/bin/$1" ]] && "$dest/bin/$1" --version 2>&1 | grep -q "version $version"; then
    echo "$name $version already in $dest/bin"; return
  fi
  curl -fsSL -o "$dest/dl/$tgz" "$base/$tgz"
  curl -fsSL -o "$dest/dl/$name-sha256sums.txt" "$base/sha256sums.txt"
  (cd "$dest/dl" && grep " $tgz\$" "$name-sha256sums.txt" | sha256sum -c -)
  tar -C "$dest/dl" -xzf "$dest/dl/$tgz"
  for b in "$@"; do cp "$dest/dl/$name-$version.linux-amd64/$b" "$dest/bin/$b"; done
  echo "$name $version -> $dest/bin"
}
fetch prometheus "$PROM_VERSION" prometheus promtool
fetch alertmanager "$AM_VERSION" alertmanager amtool
