#!/usr/bin/env bash
# check-consumer-boundary.sh verifies that a consumer importing only the core
# github.com/mediusfy/modulex package does not compile in any integration
# adapter (chi, nats, rabbitmq, watermill, otel, httpx, grpc, or future
# adapters) as a build dependency.
#
# examples/external-consumer is a standalone Go module (own go.mod, replacing
# github.com/mediusfy/modulex with the local checkout) that imports only the
# core package, so its build graph reflects what a real external consumer
# would pull in.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../examples/external-consumer"

go build -o /dev/null ./...

# Allowlist of permitted non-stdlib packages (first path segment contains a dot).
# Any other external or adapter package fails the boundary check by default.
# internal/checkrun (the health/readiness check runner behind
# Manager.DiagnosticsWithChecks) is stdlib-only; any third-party package it
# ever pulled in would itself show up below and fail this check.
allowed='^github\.com/mediusfy/modulex(/apperrors|/internal/checkrun|/examples/external-consumer)?$'
unexpected="$(go list -deps . | grep -E '^[^/]+\.[^/]+/' | grep -E -v "$allowed" || true)"
if [[ -n "$unexpected" ]]; then
    echo "error: external-consumer example compiled in unexpected non-core dependencies:" >&2
    echo "$unexpected" >&2
    exit 1
fi

echo "ok: external-consumer builds without pulling in any integration adapter"
