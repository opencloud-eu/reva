#!/bin/bash
# Throwaway: hunt the unstable specs of opencloud-eu/reva#1167. Never merge.
# Loops the command of `make test` (with -count=1, so that nothing comes from
# the test cache) for about 25 minutes. Stops at the first failure of the
# "changed by another process" specs and prints that run's full log.
set -u
pkgs=$(go list ./... | grep -v /tests/integration | grep -v /tests/benchmark)
deadline=$((SECONDS + 25 * 60))
run=0
# start a new run only if it can still finish before the deadline
while [ $((deadline - SECONDS)) -gt 300 ]; do
  run=$((run + 1))
  start=$SECONDS
  log=/tmp/make-test-$run.log
  go test -count=1 -coverprofile coverage.out -race $pkgs > "$log" 2>&1
  if grep -q '\[FAIL\].*changed by another process' "$log"; then
    echo "=== run $run: target specs failed, full log follows"
    cat "$log"
    exit 1
  fi
  if grep -q '^FAIL' "$log"; then
    echo "=== run $run: other failure"
    grep -e '^FAIL' -e '\[FAIL\]' "$log"
  fi
  echo "=== run $run done in $((SECONDS - start))s"
done
echo "=== the target specs did not fail in $run runs"
