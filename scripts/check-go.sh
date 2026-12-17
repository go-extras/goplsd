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

# A cgo engine scenario rebuilds from an empty private Go cache after
# each observed input change. Run the two disjoint sets with the same
# packages and flags so neither a new test nor a race pass can be lost.
test_groups() (
  local timeout=$1 cgo_timeout=$2 exclude=$3
  shift 3
  if [[ " $* " == *' -race '* && -z "${GOPLSD_TEST_BINARY:-}" && -z "${GOPLSD_TEST_CGO_ADAPTER:-}" ]]; then
    # Keep the engine under -race and use the normal broker for its compiler children.
    local adapter_dir
    adapter_dir=$(mktemp -d)
    trap 'rm -rf "$adapter_dir"' EXIT
    GOPLSD_TEST_CGO_ADAPTER="$adapter_dir/goplsd$("$go_command" env GOEXE)"
    "$go_command" build -trimpath -o "$GOPLSD_TEST_CGO_ADAPTER" ./cmd/goplsd
    export GOPLSD_TEST_CGO_ADAPTER
  fi
  local cgo='^TestEngine(Inline)?Cgo'
  local skip="$cgo"
  if [[ -n "$exclude" ]]; then
    skip+="|$exclude"
  fi
  "$go_command" test -timeout="$timeout" -skip="$skip" "$@"
  "$go_command" test -timeout="$cgo_timeout" -run="$cgo" "$@"
)

case "${1:-}" in
  build)
    build
    ;;
  test)
    test_timeout=4m
    if [[ "$("$go_command" env GOHOSTOS)" == windows ]]; then
      # On Windows the service suite can outlast six minutes while its
      # integration tests are still progressing. Keep it below the CI job
      # limit and separate from the cold cgo integration budget.
      test_timeout=9m
    fi
    test_groups "$test_timeout" 40m "" ./...
    ;;
  race)
    # The process-independent internal packages run under the detector on Linux.
    # Add scoped subprocess/platform gates when those implementations exist.
    # internal/service takes 90-155 s under the detector on a hosted runner,
    # and a slower runner has pushed it past 3 minutes with no hung test.
    test_groups 6m 40m "" -race ./internal/...
    ;;
  private-service)
    test_groups 10m 80m "" -v -count=2 ./internal/backend ./internal/localipc ./internal/project ./internal/keeper ./internal/supervisor ./internal/service ./internal/cli ./internal/parity
    ;;
  packaged-service)
    shift
    # The native release job runs the soak separately with its own deadline.
    cgo_timeout=40m
    if [[ "$("$go_command" env GOHOSTOS GOHOSTARCH)" == $'darwin\namd64' ]]; then
      # Cold private cache rebuilds take longer on hosted Intel Macs.
      cgo_timeout=75m
    fi
    test_groups 18m "$cgo_timeout" '^TestNativeSoak$' -json -count=1 "$@"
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
    "$binary" serve --backend "$smoke_dir/gopls" >"$smoke_dir/stdout.txt" 2>"$smoke_dir/stderr.txt" || status=$?
    if [[ "$status" != 2 || -s "$smoke_dir/stdout.txt" ]]; then
      printf 'serve with an incomplete backend selection must return exit 2 with no stdout; got exit %s\n' "$status" >&2
      exit 1
    fi
    grep -qi 'requires --backend' "$smoke_dir/stderr.txt"
    printf 'CLI smoke passed (%s).\n' "$("$go_command" env GOOS GOARCH | tr '\n' ' ')"
    ;;
  *)
    printf 'Usage: %s {build|test|race|private-service|packaged-service|mod-check|smoke}\n' "$0" >&2
    exit 2
    ;;
esac
