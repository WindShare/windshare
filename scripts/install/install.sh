#!/usr/bin/env bash
# A source checkout and a release binary bundle share this installation entry.
set -euo pipefail
# Ignore interactive CDPATH search rules so relative `cd` calls stay anchored to
# the working directory and never print matched paths into command substitutions.
unset CDPATH
source_root="$(cd -- "$(dirname -- "$0")/../.." && pwd -P)"
destination="${1:-${HOME%/}/.local/bin}"
mkdir -p -- "$destination"
destination="$(cd -- "$destination" && pwd -P)"
# Source identity takes precedence over untracked executables left by local builds.
if [ -e "$source_root/go.mod" ]; then
  (
    cd -- "$source_root"
    export GOWORK=off
    go run ./scripts/ci/_piondeps
    ldflags=""
    if [ -e "$source_root/.git" ] && [ -d "$source_root/scripts/ci/_windstamp" ]; then
      ldflags="$(go run ./scripts/ci/_windstamp 2>/dev/null || true)"
      ldflags="${ldflags%$'\r'}"
    fi
    if [ -n "$ldflags" ]; then
      go build -trimpath -buildvcs=false -ldflags "$ldflags" -o "${destination%/}/wind" ./cmd/wind
    else
      go build -trimpath -buildvcs=false -o "${destination%/}/wind" ./cmd/wind
    fi
  )
elif [ -f "$source_root/wind" ]; then
  install -m 0755 -- "$source_root/wind" "${destination%/}/wind"
else
  echo "Expected a complete source checkout/source bundle or a release binary bundle." >&2
  exit 1
fi
echo "Installed ${destination%/}/wind. Automatic firewall setup is unavailable on this platform; sharing can use relay."
