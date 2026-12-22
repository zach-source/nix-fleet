#!/usr/bin/env bash
# Runs backup.sh with a stub k0s and a stub mount, and real age encryption.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
t=$(mktemp -d)
export TMPDIR=$t/tmp MNT=$t/nas NFS=nas:/x KEEP=3
mkdir -p "$TMPDIR" "$MNT" "$t/src/pki"
age-keygen -o "$t/key" 2>/dev/null
RECIPIENTS=$(age-keygen -y "$t/key")
export RECIPIENTS
echo data >"$t/src/etcd-snapshot.db"
echo ca >"$t/src/pki/ca.key"
echo sa >"$t/src/pki/sa.key"

printf '#!%s\ntar -czf "${2#--save-path=}/k0s_backup_x.tar.gz" -C %s .\n' "$BASH" "$t/src" >"$t/k0s"
printf '#!%s\nexit "${MOUNT_RC:-0}"\n' "$BASH" >"$t/mount"
chmod +x "$t/k0s" "$t/mount"
export K0S=$t/k0s MOUNT_NFS=$t/mount
dest=$MNT/k0s/$(hostname -s)
run() { bash "$here/backup.sh" >"$t/out" 2>&1; }
fail() { echo "FAIL: $1"; cat "$t/out"; exit 1; }
count() { find "$dest" -name 'k0s-*.age' | wc -l; }

run || fail "a normal backup"
grep -q '^k0s backup ok: ' "$t/out" || fail "the success line for the alert"
age -d -i "$t/key" "$dest"/k0s-*.age | tar -tz | grep -q etcd-snapshot.db || fail "decrypt and read"

touch "$dest"/k0s-2020010{1,2,3}T000000Z.tar.gz.age "$dest/keep-me"
run || fail "a backup with old files"
[ "$(count)" -eq 3 ] || fail "keep 3 backups, found $(count)"
[ ! -e "$dest/k0s-20200101T000000Z.tar.gz.age" ] || fail "the oldest must go"
[ -e "$dest/keep-me" ] || fail "other files must stay"

before=$(count)
MOUNT_RC=1 run && fail "no NAS must fail"
rm "$t/src/etcd-snapshot.db"
run && fail "an archive without etcd data must fail"
[ "$(count)" -eq "$before" ] || fail "a failed run must not remove backups"
if grep -q '^k0s backup ok' "$t/out"; then fail "a failed run must not report success"; fi
echo "backup_test: ok"
