#!/usr/bin/env bash
# From repository root, run bash integration/ipv6upnp/run.sh on Linux with Docker.
set -euo pipefail
lab=integration/ipv6upnp
tmp=$(mktemp -d)
trap 'rm -f "$tmp/peer"; rmdir "$tmp"' EXIT
CGO_ENABLED=0 go test -tags ipv6lab -c -o "$tmp/peer" "./$lab"
image=$(docker build -q - < "$lab/Dockerfile")
docker run --rm -i --network none --cap-add NET_ADMIN --cap-add SYS_ADMIN \
    --sysctl net.ipv6.conf.all.disable_ipv6=0 --sysctl net.ipv6.conf.default.disable_ipv6=0 \
    --sysctl net.ipv6.conf.all.forwarding=1 -v "$tmp/peer:/peer:ro" "$image" bash -s < "$lab/topology.sh"
