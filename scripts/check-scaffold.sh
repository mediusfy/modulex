#!/usr/bin/env bash
# check-scaffold.sh proves ADR-0031's scaffolding success criterion: "A
# generated module passes the official test harness and boundary analyzer."
#
# It generates two sibling feature modules with tools/scaffold into a
# throwaway consumer module outside the repository (its go.mod requires
# github.com/mediusfy/modulex, replaced with this checkout, and pins the same
# dependency versions and go.sum as the root module, so no network is needed
# once the root module's dependencies, and those of tools/scaffold and
# tools/modboundary (golang.org/x/tools), are in the module cache). Then it:
#
#   1. vets the generated code and runs its generated tests (which drive the
#      modtest harness: lifecycle order, rollback, resource ownership,
#      cancellation) under the race detector;
#   2. runs the modboundary analyzer over it and requires a clean result;
#   3. plants one forbidden cross-module import (invoicing -> billing/adapters)
#      and requires the analyzer to reject it, so an inert analyzer cannot
#      pass step 2;
#   4. swaps it for an allowed import (invoicing -> billing/ports) and
#      requires the analyzer to accept it.
#
# Nothing is written inside the repository, so this is safe to run alongside
# go test ./... (for example under make -j). The throwaway directories are
# always removed on exit.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
consumer="example.com/scaffoldcheck"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT
bin_dir="$tmp_dir/bin"
work_dir="$tmp_dir/work"
mkdir "$bin_dir" "$work_dir"

(cd "$repo_root/tools/scaffold" && go build -o "$bin_dir/scaffold" ./cmd/scaffold)
(cd "$repo_root/tools/modboundary" && go build -o "$bin_dir/modboundary" ./cmd/modboundary)

# The consumer go.mod reuses the root module's go directive and require
# blocks (dropping its module line and retract directives, which only make
# sense for modulex itself), so the generated code builds against exactly
# the dependency versions this checkout is tested with.
{
	echo "module $consumer"
	awk '
		/^module / { next }
		/^retract \(/ { skip = 1; next }
		skip && /^\)/ { skip = 0; next }
		skip { next }
		/^retract / { next }
		{ print }
	' "$repo_root/go.mod"
	printf '\nrequire github.com/mediusfy/modulex v0.0.0\n'
} >"$work_dir/go.mod"
# go mod edit quotes the path when it needs it (for example a checkout
# path containing spaces).
(cd "$work_dir" && go mod edit -replace="github.com/mediusfy/modulex=$repo_root")
cp "$repo_root/go.sum" "$work_dir/go.sum"

for feature in billing invoicing; do
	"$bin_dir/scaffold" -name "$feature" -out "$work_dir" >/dev/null
done

cd "$work_dir"
export GOFLAGS=-mod=mod

echo "--- go vet (generated modules) ---"
go vet ./...

echo "--- go test -race (generated modules, modtest harness) ---"
go test -race -count=1 ./...

echo "--- modboundary (generated modules) ---"
"$bin_dir/modboundary" -root="$consumer" ./...

cross="$work_dir/invoicing/cross_boundary.go"

printf 'package invoicing\n\nimport _ "%s/billing/adapters"\n' "$consumer" >"$cross"
set +e
"$bin_dir/modboundary" -root="$consumer" ./... >/dev/null 2>&1
status=$?
set -e
# singlechecker exits 3 when the analyzer reports diagnostics; any other
# non-zero status is a load or build failure, which must not count as a catch.
if [[ "$status" -ne 3 ]]; then
	echo "FAIL: expected modboundary to report the forbidden import of billing/adapters from invoicing (exit 3), got exit $status" >&2
	exit 1
fi
echo "ok: modboundary rejects a forbidden cross-module import"

printf 'package invoicing\n\nimport _ "%s/billing/ports"\n' "$consumer" >"$cross"
"$bin_dir/modboundary" -root="$consumer" ./...
echo "ok: modboundary accepts a ports-only cross-module import"

echo "ok: generated modules pass the modtest harness and the boundary analyzer"
