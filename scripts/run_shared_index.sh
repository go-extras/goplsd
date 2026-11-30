#!/usr/bin/env bash
# Run the frozen shared-index experiment against a prepared Linux environment.
set -euo pipefail

if [[ $# != 5 ]]; then
    echo "usage: bash scripts/run_shared_index.sh small|ptah RUN_DIR GO GOPLS INDEX" >&2
    exit 2
fi
corpus=$1
run=$2
go=$3
backend=$4
candidate=$5
repository=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repository"

mkdir -p "$run"
run=$(cd "$run" && pwd)
if [[ ! -f "$run/input/fixture.json" ]]; then
    if [[ -e "$run/input" ]]; then
        printf 'Incomplete preparation in %s. Choose a new RUN_DIR or move the incomplete input aside.\n' "$run/input" >&2
        exit 1
    fi
    python3 scripts/shared_index_oracle.py prepare "$corpus" --go "$go" --prepared "$run/input"
fi
if [[ ! -f "$run/oracle.json" ]]; then
    python3 scripts/shared_index_oracle.py oracle "$corpus" --go "$go" --backend "$backend" \
        --prepared "$run/input" --output "$run/oracle.json"
fi
if [[ "$corpus" == small && ! -f "$run/controls.json" ]]; then
    python3 scripts/shared_index_controls.py --go "$go" --backend "$backend" --candidate "$candidate" \
        --prepared "$run/input" --output "$run/controls.json"
fi
resume=()
if [[ -f "$run/observations.json" ]]; then
    resume+=(--resume)
fi
python3 scripts/scale_shared_index.py "$corpus" --go "$go" --backend "$backend" --candidate "$candidate" \
    --prepared "$run/input" --oracle "$run/oracle.json" --output "$run/observations.json" "${resume[@]}"
