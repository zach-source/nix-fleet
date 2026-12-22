#!/usr/bin/env bash
# nixfleet-cp-guard: only one k0s control-plane node can be down at a time.
#
#   acquire [reboot]  Take the cluster-wide lock. Then make sure that all other
#                     members are healthy. Wait up to CP_TIMEOUT seconds.
#   release           Wait until this node is healthy. Then drop the lock.
#   status            Show the lock holder and the health of each member.
#
# The lock is a Lease in kube-system. The API server makes its creation atomic.
# The lock stays in place if this node does not become healthy again.
# Then the other members refuse to go down.
set -uo pipefail

MEMBERS="${CP_MEMBERS:-@members@}" # "name=address name=address ..."
TIMEOUT="${CP_TIMEOUT:-600}"
INTERVAL="${CP_INTERVAL:-5}"
SELF="${CP_SELF:-$(hostname -s)}"
ADMIN_CONF="${CP_ADMIN_CONF:-/var/lib/k0s/pki/admin.conf}"
REBOOT_MARK="${CP_REBOOT_MARK:-/var/lib/nixfleet/cp-guard.reboot}"
BOOT_ID_FILE="${CP_BOOT_ID_FILE:-/proc/sys/kernel/random/boot_id}"
LEASE=nixfleet-control-plane

log() { echo "[cp-guard] $*"; }

# k <address> <kubectl args>: use the API server of one member directly.
k() {
  local addr=$1
  shift
  timeout 15 k0s kubectl --server="https://$addr:6443" --request-timeout=5s "$@"
}

address() {
  local m
  for m in $MEMBERS; do [ "${m%%=*}" = "$1" ] && echo "${m#*=}" && return 0; done
  return 1
}

# readyz includes etcd, so it also proves that the member has quorum.
healthy() {
  local addr
  addr=$(address "$1") || return 1
  [ "$(k "$addr" get --raw=/readyz 2>/dev/null)" = ok ] &&
    [ "$(k "$addr" get node "$1" -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" = True ]
}

unhealthy_peers() {
  local m n
  for m in $MEMBERS; do
    n=${m%%=*}
    [ "$n" = "$SELF" ] || healthy "$n" || printf '%s ' "$n"
  done
}

# Print the address of the first member that answers.
server() {
  local m
  for m in $MEMBERS; do
    [ "$(k "${m#*=}" get --raw=/readyz 2>/dev/null)" = ok ] && echo "${m#*=}" && return 0
  done
  return 1
}

holder() { k "$1" -n kube-system get lease "$LEASE" --ignore-not-found -o 'jsonpath={.spec.holderIdentity}' 2>/dev/null; }

take() {
  k "$1" create -f - >/dev/null 2>&1 <<LEASE
apiVersion: coordination.k8s.io/v1
kind: Lease
metadata: {name: $LEASE, namespace: kube-system}
spec: {holderIdentity: $SELF}
LEASE
}

drop() { k "$1" -n kube-system delete lease "$LEASE" --ignore-not-found >/dev/null; }

try_acquire() {
  local s h bad mine=no
  s=$(server) || { why="no API server answers"; return 1; }
  h=$(holder "$s") || { why="cannot read the lock"; return 1; }
  if [ -z "$h" ]; then
    take "$s" && mine=yes
    h=$(holder "$s")
  fi
  [ "$h" = "$SELF" ] || { why="${h:-an unknown node} holds the lock"; return 1; }
  # Check the peers after the lock. No other member can start to go down now.
  bad=$(unhealthy_peers)
  [ -z "$bad" ] && return 0
  why="not healthy: $bad"
  [ "$mine" = yes ] && drop "$s"
  return 1
}

acquire() {
  local end=$((SECONDS + TIMEOUT)) why="" last=""
  until try_acquire; do
    [ "$why" = "$last" ] || log "wait: $why"
    last=$why
    [ $SECONDS -lt $end ] || { log "REFUSED: $why. $SELF must stay up."; return 1; }
    sleep "$INTERVAL"
  done
  if [ "${1:-}" = reboot ]; then
    mkdir -p "$(dirname "$REBOOT_MARK")" && cp "$BOOT_ID_FILE" "$REBOOT_MARK" || return 1
  fi
  log "$SELF holds the lock"
}

release() {
  local end=$((SECONDS + TIMEOUT)) s h
  # A reboot is scheduled and did not occur yet. Keep the lock.
  if [ -f "$REBOOT_MARK" ] && cmp -s "$REBOOT_MARK" "$BOOT_ID_FILE"; then
    log "a reboot is pending, so $SELF keeps the lock"
    return 0
  fi
  until healthy "$SELF"; do
    [ $SECONDS -lt $end ] || { log "$SELF is not healthy, so it keeps the lock"; return 1; }
    sleep "$INTERVAL"
  done
  s=$(address "$SELF")
  h=$(holder "$s") || { log "cannot read the lock"; return 1; }
  if [ "$h" = "$SELF" ]; then drop "$s" || return 1; fi
  rm -f "$REBOOT_MARK"
  log "$SELF is healthy and does not hold the lock"
}

status() {
  local s m n
  s=$(server) && log "lock holder: $(holder "$s" | grep . || echo none)" || log "no API server answers"
  for m in $MEMBERS; do
    n=${m%%=*}
    if healthy "$n"; then log "$n healthy"; else log "$n NOT healthy"; fi
  done
}

address "$SELF" >/dev/null || { log "$SELF is not in the member list: $MEMBERS"; exit 2; }
# Before the first join there is no cluster to protect.
[ -f "$ADMIN_CONF" ] || { log "$SELF is not a control-plane member yet"; exit 0; }

case "${1:-}" in
  acquire) acquire "${2:-}" ;;
  release) release ;;
  cancel-reboot) rm -f "$REBOOT_MARK" && release ;;
  status) status ;;
  *) echo "usage: $0 acquire [reboot] | release | cancel-reboot | status" >&2; exit 2 ;;
esac
