#!/usr/bin/env bash
# Back up the k0s control plane to a NAS, encrypted with age.
# Installed by modules/k0s-backup.nix. That file tells how to restore.
#
# The archive has the cluster CA keys, so only the encrypted file leaves the
# host. systemd gives this script a private /tmp and a private mount namespace,
# and removes both. So the script has no cleanup of its own.
set -euo pipefail
umask 077

: "${NFS:?}" "${RECIPIENTS:?}" "${KEEP:?}" "${MNT:?}"
K0S=${K0S:-/usr/local/bin/k0s}
AGE=${AGE:-age}
MOUNT_NFS=${MOUNT_NFS:-mount.nfs4}

die() {
  echo "k0s backup FAILED: $*" >&2
  exit 1
}

work=$(mktemp -d)
host=$(hostname -s)

"$K0S" backup --save-path="$work" >"$work/log" 2>&1 || {
  tail -n 5 "$work/log" >&2
  die "k0s backup did not finish"
}
plain=$(find "$work" -name 'k0s_backup_*.tar.gz')
[ -f "$plain" ] || die "k0s made no archive"

# A backup without the etcd data or the CA key cannot restore the cluster.
tar -tzf "$plain" >"$work/list" || die "the archive is damaged"
for want in etcd-snapshot.db pki/ca.key pki/sa.key; do
  grep -qF "$want" "$work/list" || die "the archive has no $want"
done

args=()
for r in $RECIPIENTS; do args+=(-r "$r"); done
name="k0s-$(date -u +%Y%m%dT%H%M%SZ).tar.gz.age"
"$AGE" "${args[@]}" -o "$work/$name" "$plain" || die "encryption failed"

# soft: an unavailable NAS gives an error and does not block the host.
"$MOUNT_NFS" "$NFS" "$MNT" -o rw,soft,timeo=100,retrans=3,noexec,nosuid ||
  die "cannot mount $NFS"
dest="$MNT/k0s/$host"
mkdir -p "$dest"
cp "$work/$name" "$dest/.partial"
sync "$dest/.partial"
cmp -s "$work/$name" "$dest/.partial" || die "the copy on the NAS is different"
mv "$dest/.partial" "$dest/$name"

# Only a successful run removes old backups, and it always keeps the newest.
find "$dest" -maxdepth 1 -name 'k0s-*.tar.gz.age' | sort | head -n "-$KEEP" |
  while read -r old; do rm -- "$old"; done

# The alert K0sBackupMissing looks for this text.
echo "k0s backup ok: $host/$name $(stat -c %s "$dest/$name") bytes"
