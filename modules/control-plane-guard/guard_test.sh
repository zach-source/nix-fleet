#!/usr/bin/env bash
# Tests guard.sh against a stub `k0s kubectl` that keeps its state in files.
# Each member is healthy when the file up/<address> exists.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
mkdir "$t/bin" "$t/up"
touch "$t/admin.conf" "$t/up/1" "$t/up/2" "$t/up/3"
echo boot-1 >"$t/boot"
# The Nix build sandbox has no /usr/bin/env, so use the path of this bash.
echo "#!$BASH" >"$t/bin/k0s"
cat >>"$t/bin/k0s" <<'STUB'
shift # kubectl
addr=${1#--server=https://} addr=${addr%:6443}
[ -e "$T/up/$addr" ] || exit 1
case "$*" in
  *--raw=/readyz*) printf ok ;;
  *"get node "*) n=$(sed 's/.*get node n\([0-9]\).*/\1/' <<<"$*"); [ -e "$T/up/$n" ] && printf True || printf Unknown ;;
  *"get lease"*) cat "$T/lease" 2>/dev/null || true ;;
  *"create -f -"*) (set -C; sed -n 's/.*holderIdentity: \(.*\)}/\1/p' | tr -d '\n' >"$T/lease") 2>/dev/null ;;
  *"delete lease"*) rm -f "$T/lease" ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
STUB
printf '#!/bin/sh\nshift\nexec "$@"\n' >"$t/bin/timeout"
chmod +x "$t/bin/k0s" "$t/bin/timeout"

guard() { # <node> <args>
  local self=$1
  shift
  T=$t PATH="$t/bin:$PATH" CP_MEMBERS="n1=1 n2=2 n3=3" CP_SELF=$self CP_TIMEOUT=0 CP_INTERVAL=0 \
    CP_ADMIN_CONF="$t/admin.conf" CP_REBOOT_MARK="$t/mark" CP_BOOT_ID_FILE="$t/boot" \
    bash "$here/guard.sh" "$@" >"$t/out" 2>&1
}
fail() { echo "FAIL: $*"; cat "$t/out"; exit 1; }
held_by() { [ "$(cat "$t/lease" 2>/dev/null)" = "$1" ] || fail "lock is held by '$(cat "$t/lease" 2>/dev/null)', want '$1'"; }

guard n1 acquire || fail "acquire with all members healthy"; held_by n1
guard n1 acquire || fail "the holder can acquire again"
guard n2 acquire && fail "a second member got the lock"; held_by n1
guard n1 release || fail "release"; held_by ""

rm "$t/up/3"
guard n1 acquire && fail "acquired while a peer was down"; held_by ""
guard n3 acquire || fail "the member that is down must be able to take the lock"; held_by n3
guard n3 release && fail "released while not healthy"; held_by n3
touch "$t/up/3"; guard n3 release || fail "release after repair"; held_by ""

guard n2 acquire reboot || fail "acquire reboot"
guard n2 release || fail "release before the reboot"; held_by n2 # still the same boot
echo boot-2 >"$t/boot"; guard n2 release || fail "release after the reboot"; held_by ""
guard n2 acquire reboot && guard n2 cancel-reboot || fail "cancel-reboot"; held_by ""

rm "$t/up/"*; guard n1 acquire && fail "acquired with no API server"
rm "$t/admin.conf"; guard n1 acquire || fail "a node that is not a member yet has nothing to guard"
guard n9 acquire && fail "accepted a host that is not in the list"
echo "guard.sh: all checks passed"
