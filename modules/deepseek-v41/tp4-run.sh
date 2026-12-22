#!/bin/bash
# Managed by NixFleet: modules/deepseek-v41.nix (do not edit on the host).
#
# Starts the four TP=4 ranks, then stays in the foreground while /health answers.
# The recipe's own supervisor restarts a dead rank in about 1 minute, but it
# stops after 5 failures in 1 hour. This script exits only after DOWN_LIMIT
# seconds without an answer. It stops all ranks first, and systemd starts them.
set -euo pipefail

RECIPE=${RECIPE:-/home/deploy/src/ds41f-4x}
HEALTH_URL=${HEALTH_URL:-http://127.0.0.1:8888/health}
DOWN_LIMIT=${DOWN_LIMIT:-600}
INTERVAL=${INTERVAL:-15}

# The engine load took about 15 min on 2026-12-21.
# If it fails (a Spark is down), systemd runs this script again after 60 s.
timeout 1800 "$RECIPE/start.sh" &
start=$!
# start.sh holds the recipe's lock during the load, and stop.sh fails without it.
# So a stop must end start.sh first. This is why the unit has no ExecStop.
trap 'trap "" TERM; kill "$start" 2>/dev/null || true; wait "$start" || true; "$RECIPE/stop.sh"; exit 0' TERM
wait "$start"

SECONDS=0 # time since the last good answer
while ((SECONDS < DOWN_LIMIT)); do
  if curl -sf -m 10 -o /dev/null "$HEALTH_URL"; then SECONDS=0; fi
  sleep "$INTERVAL"
done
echo "$HEALTH_URL did not answer for ${SECONDS} s. Restart all ranks."
"$RECIPE/stop.sh" || true
exit 1
