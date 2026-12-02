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
# The hosted job applies its own deadline to the complete suite.
if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
  go test -timeout=0 -race -count=1 ./...
else
  go test -race -count=1 ./...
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
