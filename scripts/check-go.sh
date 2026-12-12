#!/usr/bin/env bash
# Shared local/CI commands; Git for Windows supplies Bash for native Windows CI.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
go_command=${GO:-go}

build() {
  mkdir -p bin
  binary="bin/goplsd$("$go_command" env GOEXE)"
  "$go_command" build -trimpath -o "$binary" ./cmd/goplsd
}

case "${1:-}" in
  build)
    build
    ;;
  test)
    test_timeout=4m
    if [[ "$("$go_command" env GOHOSTOS)" == windows ]]; then
      # On Windows the service suite can exceed four minutes while its
      # integration tests are still progressing through separate Go builds.
      test_timeout=6m
    fi
    "$go_command" test -timeout="$test_timeout" ./...
    ;;
  race)
    # The process-independent internal packages run under the detector on Linux.
    # Add scoped subprocess/platform gates when those implementations exist.
    "$go_command" test -race -timeout=3m ./internal/...
    ;;
  mod-check)
    "$go_command" mod tidy -diff
    ;;
  smoke)
    build
    smoke_dir=$(mktemp -d)
    trap 'rm -rf "$smoke_dir"' EXIT
    "$binary" --help >"$smoke_dir/help.txt"
    grep -qi 'usage' "$smoke_dir/help.txt"
    "$binary" version >"$smoke_dir/version.txt"
    grep -q '^goplsd ' "$smoke_dir/version.txt"
    status=0
    "$binary" serve >"$smoke_dir/stdout.txt" 2>"$smoke_dir/stderr.txt" || status=$?
    if [[ "$status" != 2 || -s "$smoke_dir/stdout.txt" ]]; then
      printf 'serve without an explicit backend must return exit 2 with no stdout; got exit %s\n' "$status" >&2
      exit 1
    fi
    grep -qi 'requires --backend' "$smoke_dir/stderr.txt"
    printf 'CLI smoke passed (%s).\n' "$("$go_command" env GOOS GOARCH | tr '\n' ' ')"
    ;;
  *)
    printf 'Usage: %s {build|test|race|mod-check|smoke}\n' "$0" >&2
    exit 2
    ;;
esac
