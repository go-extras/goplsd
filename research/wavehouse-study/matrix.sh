#!/bin/bash
# Run the #431 cells in a fixed order. A finished cell is skipped on resume.
#
# Container layout, all on one ext4 volume:
#   /lab/study                 this directory
#   /lab/src/wavehouse         the pinned checkout
#   /lab/prep/modcache         `go mod download` of the checkout
#   /lab/bigcache/modcache     the same plus `go mod download all` of Kubernetes,
#                              Grafana and Vault
#   /lab/nodeprep/overlay      node_modules, docs/node_modules and
#                              tests/e2e/sdk/node_modules after
#                              `pnpm install --frozen-lockfile --ignore-scripts`
#   /lab/bin                   gopls and goplsd
#   /lab/results/oracle.json   from `run.py oracle`
#   /lab/study-analyses-off.json
#       {"analyses": {NAME: false, ...}} for every analyzer in `gopls api-json`
set -uo pipefail
umask 077
out=/lab/results/cells
mkdir -p "$out" /lab/w
common=(--oracle /lab/results/oracle.json --source /lab/src/wavehouse --go /usr/local/go/bin/go
        --gopls /lab/bin/gopls --goplsd /lab/bin/goplsd)
run() { # name modcache [driver args...]
  local name=$1 modcache=$2
  shift 2
  if [ -s "$out/$name.json" ]; then
    return
  fi
  # Other users share the host. Wait up to 30 minutes for the one-minute
  # load to fall below 5.5 so a cell is not timed under heavy contention.
  local waited=0
  while awk '{exit !($1 >= 5.5)}' /proc/loadavg && [ "$waited" -lt 1800 ]; do
    sleep 15
    waited=$((waited + 15))
  done
  echo "$(date -u +%H:%M:%S) start $name load $(cut -d' ' -f1-3 /proc/loadavg) waited ${waited}s"
  python3 /lab/study/run.py cell "${common[@]}" --modcache "$modcache" --work "/lab/w/$name" \
    --output "$out/$name.json.tmp" "$@" && mv "$out/$name.json.tmp" "$out/$name.json"
  echo "$(date -u +%H:%M:%S) done $name rc=$?"
}
mc=/lab/prep/modcache
for rep in 1 2 3; do
  if [ $((rep % 2)) -eq 1 ]; then arms=(stock goplsd); else arms=(goplsd stock); fi
  for shape in "1 identical" "3 identical" "3 diverged" "5 identical" "5 diverged"; do
    read -r count state <<<"$shape"
    for arm in "${arms[@]}"; do
      run "$arm-$count-$state-r$rep" "$mc" --arm "$arm" --count "$count" --state "$state" --repetition "$rep"
    done
  done
done
if [ "${VARIANTS:-1}" = 1 ]; then
  for rep in 1 2; do
    run "stock-1-warm-r$rep" "$mc" --arm stock --warm --repetition "$rep"
    run "goplsd-1-warm-r$rep" "$mc" --arm goplsd --warm --repetition "$rep"
    run "stock-1-noanalyzers-r$rep" "$mc" --arm stock --repetition "$rep" --settings "$(cat /lab/study-analyses-off.json)"
    run "stock-1-notests-r$rep" "$mc" --arm stock --strip-tests --repetition "$rep"
    run "goplsd-1-notests-r$rep" "$mc" --arm goplsd --strip-tests --repetition "$rep"
    run "stock-1-cgo-r$rep" "$mc" --arm stock --env CGO_ENABLED=1 --repetition "$rep"
    big=/lab/bigcache/modcache
    run "stock-1-bigcache-r$rep" "$big" --arm stock --repetition "$rep"
    run "goplsd-1-bigcache-r$rep" "$big" --arm goplsd --repetition "$rep"
    run "stock-1-bigcache-warm-r$rep" "$big" --arm stock --warm --repetition "$rep"
    run "goplsd-1-bigcache-warm-r$rep" "$big" --arm goplsd --warm --repetition "$rep"
    run "stock-3-bigcache-r$rep" "$big" --arm stock --count 3 --repetition "$rep"
    run "goplsd-3-bigcache-r$rep" "$big" --arm goplsd --count 3 --repetition "$rep"
    if [ -d /lab/nodeprep/overlay ]; then
      nm=/lab/nodeprep/overlay
      run "stock-1-nodemodules-r$rep" "$mc" --arm stock --overlay "$nm" --repetition "$rep"
      # goplsd refuses these checkouts with its default inventory budget
      # (see cells2-failed); the project filter gopls applies by default
      # admits them.
      nmf='["-**/node_modules"]'
      run "goplsd-1-nodemodules-filtered-r$rep" "$mc" --arm goplsd --overlay "$nm" --directory-filters "$nmf" --repetition "$rep"
      run "stock-3-nodemodules-r$rep" "$mc" --arm stock --count 3 --overlay "$nm" --repetition "$rep"
      run "goplsd-3-nodemodules-filtered-r$rep" "$mc" --arm goplsd --count 3 --overlay "$nm" --directory-filters "$nmf" --repetition "$rep"
    fi
  done
fi
for rep in 1 2; do
  run "stock-1-openall-r$rep" "$mc" --arm stock --open-all --repetition "$rep"
  run "goplsd-1-openall-r$rep" "$mc" --arm goplsd --open-all --repetition "$rep"
done
echo "$(date -u +%H:%M:%S) matrix finished"
