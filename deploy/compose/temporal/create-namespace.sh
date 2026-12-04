#!/bin/sh
# Creates the default namespace once the server answers; safe to re-run.
set -eu

address=${TEMPORAL_ADDRESS:-temporal:7233}
for _ in $(seq 1 30); do
  if temporal operator namespace describe -n default --address "$address" >/dev/null 2>&1 ||
     temporal operator namespace create -n default --address "$address" >/dev/null 2>&1; then
    echo "namespace default ready"
    exit 0
  fi
  sleep 2
done
echo "namespace default not created" >&2
exit 1
