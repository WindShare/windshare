#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."

SECONDS=0
echo "== vectors =="

echo "-- verify signed network directory vectors"
go test -count=1 ./core/nodedirectory -run 'Test(BrowserDirectory|TextEdge)Vectors'

echo "-- verify account authority vectors"
go test -count=1 ./core/serviceauthority

echo "-- verify protocol-contract vectors"
go test -count=1 ./core/internal/protocolcontract ./core/pairing/internal/spake2

echo "-- verify peer-signaling vectors"
go test -count=1 ./connectivity/v2signal
echo "-- verify diagnostic-correlation vectors"
go test -count=1 ./core/diagnostics -run 'Test(CorrelationV1|DiagnosticCorrelationVectors)'

echo "== vectors: PASS in ${SECONDS}s =="
