#!/usr/bin/env bash
# Every component directory needs a depguard rule in .golangci.yml (ADR 0011).
set -eu
status=0
for dir in services/* sims/* apps/*; do
  [ -d "$dir" ] || continue
  name=${dir#*/}
  if ! grep -q "^        $name:\$" .golangci.yml; then
    echo "no depguard rule for $dir: add one to .golangci.yml (ADR 0011)"
    status=1
  fi
done
exit $status
