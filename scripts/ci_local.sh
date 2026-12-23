#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"
export GOWORK=off
export PYTHONDONTWRITEBYTECODE=1

echo "==> Python lint baseline"
python3 scripts/check_python_lint.py

echo "==> terminology gate"
if git grep -nIwiE 'm[a]ster|s[l]ave'; then
  echo "Found legacy terminology."
  exit 1
fi

echo "==> module cache"
go mod download

echo "==> scope gate"
./scripts/scope_gate.sh

echo "==> scope policy mutation tests"
python3 -m unittest discover -s tests -p 'test_*.py'

echo "==> mapping gates"
for gate in huawei_sun2000_pv huawei_luna2000_storage huawei_gateway_meter_infrastructure growatt_bms_rs485_v202_storage tesla_gen3_wc3_24443_evse_current_limit; do
  python3 scripts/mapping/validate_${gate}_mapping.py
  python3 tests/test_mapping_validate_${gate}.py
done
python3 scripts/mapping/mapping_gate_graph_rules.py --self-test

echo "==> gofmt"
go_files="$(git ls-files '*.go' | LC_ALL=C sort)"
if [[ -n "$go_files" ]]; then
  unformatted="$(gofmt -l $go_files)"
  if [[ -n "$unformatted" ]]; then
    echo "gofmt required for:"
    echo "$unformatted"
    exit 1
  fi
fi

echo "==> go vet"
go vet ./...

echo "==> go build"
go build ./...

echo "==> go test (race)"
# Package driver is built once and runs in three parts beside the other packages.
driver_package="$(go list ./driver)"
other_packages="$(go list ./... | grep -Fxv "$driver_package")"
race_dir="$(mktemp -d)"
# Stops a process with everything it started. It is frozen first, so that it
# cannot start another child while its children are listed.
stop_tree() {
  local child
  kill -STOP "$1" 2>/dev/null || return 0
  for child in $(pgrep -P "$1" || true); do
    stop_tree "$child"
  done
  kill -KILL "$1" 2>/dev/null || true
}
# The test processes run in the background, where Ctrl-C does not reach them, so
# every way out of the script stops the ones that are still running.
stop_race() {
  local job
  trap '' INT TERM HUP
  for job in $(jobs -p); do
    stop_tree "$job"
  done
  wait 2>/dev/null || true
  rm -rf "$race_dir"
}
trap stop_race EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
go test -c -race -o "$race_dir/driver.test" ./driver
# The list also names examples and fuzz targets, which run their seeds. Like a
# plain go test, the parts run no benchmark.
(cd driver && "$race_dir/driver.test" -test.list '.*') |
  grep -E '^(Test|Example|Fuzz)' >"$race_dir/list"
part_pids=()
for part in 0 1 2; do
  names="$(awk -v part="$part" 'NR % 3 == part' "$race_dir/list" | paste -sd '|' -)"
  (cd driver && exec "$race_dir/driver.test" -test.run "^($names)\$" \
    -test.timeout=0 -test.paniconexit0) >"$race_dir/part$part" 2>&1 &
  part_pids+=("$!")
done
race_status=0
# The hosted job applies its own deadline to the complete suite.
# This run is in the background too: a trapped signal ends a wait at once, but
# not a foreground command.
if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
  go test -timeout=0 -race -count=1 $other_packages &
else
  go test -race -count=1 $other_packages &
fi
wait "$!" || race_status=1
for part in 0 1 2; do
  wait "${part_pids[$part]}" || race_status=1
  echo "--- $driver_package, part $((part + 1)) of 3"
  cat "$race_dir/part$part"
done
if [[ "$race_status" != 0 ]]; then
  echo "go test failed."
  exit 1
fi

if command -v golangci-lint >/dev/null 2>&1; then
  echo "==> golangci-lint"
  if ! golangci-lint version | grep -Fq "version 2.11.4 "; then
    echo "golangci-lint v2.11.4 is required."
    exit 1
  fi
  golangci-lint run ./...
elif [[ "${HELIANTHUS_EXTERNAL_LINT_JOB:-}" == "1" ]]; then
  echo "==> golangci-lint delegated to required CI lint job"
else
  echo "golangci-lint is required for local CI."
  exit 1
fi
