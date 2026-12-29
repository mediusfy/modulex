#!/usr/bin/env bash
# check-nested-release.sh verifies that nested adapter modules build the way a
# consumer would build them: against the published root module version they
# require, not against the local checkout.
#
# In the repository every nested adapter go.mod carries
#   replace github.com/mediusfy/modulex => ../
# so `make check-nested-modules` always builds against the working tree. Go
# ignores replace directives in dependencies, so once an adapter is tagged
# (for example connect/v0.1.0) consumers get exactly the root version its
# require line names. If the adapter uses root packages (often internal/...)
# that were added after that version, or the root version still contains the
# adapter's directory (before the nested-module split), the tagged adapter is
# unusable even though every in-repo check passes.
#
# For each module this script copies it to a temporary directory, drops the
# root replace directive, and runs `go build ./...` and `go vet ./...` (vet
# compiles the test files too) with the module proxy. Run it before tagging a
# nested module; it needs network access to the module proxy.
#
# Usage: scripts/check-nested-release.sh [module-dir ...]
#        (default: connect grpc kafka nats rabbitmq watermill)
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
root_module="github.com/mediusfy/modulex"

if [[ $# -eq 0 ]]; then
    set -- connect grpc kafka nats rabbitmq watermill
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

failed=()
for dir in "$@"; do
    src="$root/$dir"
    if [[ ! -f "$src/go.mod" ]]; then
        echo "error: $dir has no go.mod" >&2
        exit 2
    fi
    required="$(cd "$src" && go list -m -f '{{.Version}}' "$root_module")"
    echo "--- $dir (requires $root_module $required) ---"

    # Fail clearly when the required root version is not on the proxy yet,
    # for example when the require line was bumped before the root tag was
    # pushed, instead of with a generic build error.
    if ! (cd "$work" && GOWORK=off GOFLAGS=-mod=mod go mod download "$root_module@$required" >/dev/null 2>&1); then
        echo "error: $root_module@$required is not available from the module proxy; push that root tag first" >&2
        failed+=("$dir@$required (root version not published)")
        continue
    fi

    dst="$work/$dir"
    mkdir -p "$(dirname "$dst")"
    cp -R "$src" "$dst"
    # -mod=mod lets go update go.mod and go.sum in the temporary copy only,
    # the same resolution a consumer's `go get` performs.
    if ! (
        cd "$dst" &&
            go mod edit -dropreplace "$root_module" &&
            GOWORK=off GOFLAGS=-mod=mod go build ./... &&
            GOWORK=off GOFLAGS=-mod=mod go vet ./...
    ); then
        failed+=("$dir@$required")
    fi
done

if [[ ${#failed[@]} -gt 0 ]]; then
    echo "error: these nested modules do not build against the root version they require:" >&2
    printf '  %s\n' "${failed[@]}" >&2
    echo "Tag a root release that contains what they use, bump their require line to it, then re-run." >&2
    exit 1
fi

echo "ok: nested modules ($*) build against their required root versions"
