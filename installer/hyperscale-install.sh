#!/usr/bin/env bash
# Install Ubuntu on a ZFS mirror over LUKS2 (keyfile in the dracut initramfs).
# Run as root from the PXE recovery image. Layout on each of the two disks:
#   p1 512M ESP (one per disk, GRUB on both)
#   p2 1G   md RAID1 (metadata 1.0) -> /boot ext4
#   p3 RPOOL_SIZE LUKS2 -> rpool mirror member
#   rest    left empty
# A disk joins later with the same p1..p3 layout, then `zpool attach`.
#
# Env: DISK_A DISK_B (by-id paths), HOST, MAC (mgmt NIC), SSH_KEY,
#      MAC2 (second NIC port, optional: sets MTU 9000 on it),
#      RPOOL_SIZE (default 200G), WIPE=1 to allow wiping disks that hold data.
set -euo pipefail
: "${DISK_A:?}" "${DISK_B:?}" "${HOST:?}" "${MAC:?}" "${SSH_KEY:?}"
RPOOL_SIZE="${RPOOL_SIZE:-200G}"
SUITE=resolute
MIRROR=http://archive.ubuntu.com/ubuntu
T=/target
log() { echo "[install $(date +%T)] $*"; }

for d in "$DISK_A" "$DISK_B"; do
  [ -b "$d" ] || { echo "not a block device: $d" >&2; exit 1; }
  if [ "${WIPE:-0}" != 1 ] && [ -n "$(lsblk -nro FSTYPE,PTTYPE "$d" | tr -d ' \n')" ]; then
    echo "$d holds a partition table or file system; set WIPE=1" >&2; exit 1
  fi
done

log "packages for the live system"
apt-get -qq update
DEBIAN_FRONTEND=noninteractive apt-get -qq install -y debootstrap zfsutils-linux mdadm cryptsetup gdisk dosfstools efibootmgr >/dev/null

log "partition"
for d in "$DISK_A" "$DISK_B"; do
  wipefs -af "$d"; sgdisk --zap-all "$d" >/dev/null
  sgdisk -n1:1M:+512M -t1:EF00 -c1:ESP \
         -n2:0:+1G -t2:FD00 -c2:boot \
         -n3:0:+"$RPOOL_SIZE" -t3:8309 -c3:rpool "$d" >/dev/null
done
udevadm settle; sleep 2

log "ESPs and /boot RAID1"
mkfs.vfat -F32 -n ESP "$DISK_A-part1" >/dev/null
mkfs.vfat -F32 -n ESP2 "$DISK_B-part1" >/dev/null
mdadm --create /dev/md/boot --run --level=1 --raid-devices=2 --metadata=1.0 \
  --homehost="$HOST" --name=boot "$DISK_A-part2" "$DISK_B-part2"
mkfs.ext4 -q -F -L boot /dev/md/boot

log "LUKS2 on p3 with a keyfile"
install -d -m 700 /root/luks
dd if=/dev/urandom of=/root/luks/root.keyfile bs=64 count=1 status=none
chmod 400 /root/luks/root.keyfile
MAPS=()
for d in "$DISK_A" "$DISK_B"; do
  cryptsetup luksFormat -q --type luks2 --pbkdf argon2id --key-file /root/luks/root.keyfile "$d-part3"
  u=$(cryptsetup luksUUID "$d-part3")
  cryptsetup open --key-file /root/luks/root.keyfile --allow-discards "$d-part3" "luks-$u"
  MAPS+=("luks-$u")
done

log "rpool mirror"
zgenhostid -f
zpool create -f -o ashift=12 -o autotrim=on -o cachefile=/etc/zfs/zpool.cache \
  -O compression=zstd -O acltype=posixacl -O xattr=sa -O dnodesize=auto \
  -O normalization=formD -O relatime=on -O canmount=off -O mountpoint=/ \
  -R "$T" rpool mirror "/dev/mapper/${MAPS[0]}" "/dev/mapper/${MAPS[1]}"
zfs create -o canmount=off -o mountpoint=none rpool/ROOT
zfs create -o canmount=noauto -o mountpoint=/ rpool/ROOT/ubuntu
zfs mount rpool/ROOT/ubuntu
zfs create -o mountpoint=/home rpool/home
zfs create -o mountpoint=/var rpool/var
zfs create rpool/var/log
zfs create rpool/var/lib
zpool set bootfs=rpool/ROOT/ubuntu rpool
mkdir -p "$T/boot"; mount /dev/md/boot "$T/boot"
mkdir -p "$T/boot/efi"; mount "$DISK_A-part1" "$T/boot/efi"

log "debootstrap $SUITE"
debootstrap --components=main,restricted,universe --include=ca-certificates,locales \
  "$SUITE" "$T" "$MIRROR" >/root/debootstrap.log

log "base config"
echo "$HOST" > "$T/etc/hostname"
printf '127.0.0.1 localhost\n127.0.1.1 %s\n' "$HOST" > "$T/etc/hosts"
cat > "$T/etc/apt/sources.list.d/ubuntu.sources" <<SRC
Types: deb
URIs: $MIRROR
Suites: $SUITE $SUITE-updates $SUITE-security
Components: main restricted universe
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
SRC
rm -f "$T/etc/apt/sources.list"
install -d -m 700 "$T/etc/luks"
install -m 400 /root/luks/root.keyfile "$T/etc/luks/root.keyfile"
: > "$T/etc/crypttab"
for d in "$DISK_A" "$DISK_B"; do
  u=$(cryptsetup luksUUID "$d-part3")
  echo "luks-$u UUID=$u /etc/luks/root.keyfile luks,discard" >> "$T/etc/crypttab"
done
cat > "$T/etc/fstab" <<FSTAB
UUID=$(blkid -s UUID -o value /dev/md/boot) /boot ext4 defaults 0 2
UUID=$(blkid -s UUID -o value "$DISK_A-part1") /boot/efi vfat umask=0077 0 1
UUID=$(blkid -s UUID -o value "$DISK_B-part1") /boot/efi2 vfat umask=0077,nofail 0 1
FSTAB
mkdir -p "$T/boot/efi2" "$T/etc/zfs" "$T/etc/mdadm" "$T/etc/dracut.conf.d" "$T/etc/netplan"
cp /etc/zfs/zpool.cache "$T/etc/zfs/"
cp /etc/hostid "$T/etc/hostid"
mdadm --detail --scan > "$T/etc/mdadm/mdadm.conf"
cat > "$T/etc/dracut.conf.d/90-nixfleet.conf" <<'DRACUT'
add_dracutmodules+=" zfs crypt mdraid "
install_items+=" /etc/luks/root.keyfile /etc/crypttab /etc/hostid /etc/zfs/zpool.cache "
DRACUT
cat > "$T/etc/netplan/01-mgmt.yaml" <<NET
network:
  version: 2
  ethernets:
    mgmt:
      match: { macaddress: "$MAC" }
      dhcp4: true
      mtu: 9000
NET
chmod 600 "$T/etc/netplan/01-mgmt.yaml"
# Cilium takes the lowest MTU of all matched ports, also of a port that is down.
if [ -n "${MAC2:-}" ]; then
  cat > "$T/etc/netplan/02-port2.yaml" <<NET
network:
  version: 2
  ethernets:
    port2:
      match: { macaddress: "$MAC2" }
      optional: true
      mtu: 9000
NET
  chmod 600 "$T/etc/netplan/02-port2.yaml"
fi
# /var/log is a ZFS dataset. journald must flush to it after the mount.
# modules/hyperscale.nix manages the same file after the first apply.
mkdir -p "$T/etc/systemd/system/systemd-journal-flush.service.d"
printf '[Unit]\nAfter=zfs-mount.service\n' \
  > "$T/etc/systemd/system/systemd-journal-flush.service.d/10-zfs-mount.conf"

log "chroot: kernel, zfs, dracut, grub"
for m in dev dev/pts proc sys sys/firmware/efi/efivars run; do mount --bind "/$m" "$T/$m"; done
cat > "$T/tmp/chroot.sh" <<CHROOT
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
locale-gen en_US.UTF-8 >/dev/null
apt-get -qq update
apt-get -qq install -y --no-install-recommends dracut zfs-dracut zfsutils-linux cryptsetup mdadm >/dev/null
apt-get -qq install -y linux-image-generic linux-headers-generic grub-efi-amd64 grub-efi-amd64-signed shim-signed \
  openssh-server sudo curl xz-utils netplan.io systemd-resolved efibootmgr >/dev/null
echo "grub-efi-amd64 grub-efi/install_devices multiselect $DISK_A-part1, $DISK_B-part1" | debconf-set-selections
sed -i 's|^GRUB_TIMEOUT_STYLE=.*|GRUB_TIMEOUT_STYLE=menu|; s|^GRUB_TIMEOUT=.*|GRUB_TIMEOUT=5|' /etc/default/grub
dracut -f --regenerate-all
grub-install --target=x86_64-efi --efi-directory=/boot/efi --bootloader-id=ubuntu --recheck
mount /boot/efi2
grub-install --target=x86_64-efi --efi-directory=/boot/efi2 --bootloader-id=ubuntu-b --recheck
update-grub
useradd -m -s /bin/bash -G sudo deploy
install -d -m 700 -o deploy -g deploy /home/deploy/.ssh
echo "$SSH_KEY" > /home/deploy/.ssh/authorized_keys
chown deploy:deploy /home/deploy/.ssh/authorized_keys; chmod 600 /home/deploy/.ssh/authorized_keys
echo 'deploy ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/deploy; chmod 440 /etc/sudoers.d/deploy
systemctl enable ssh systemd-networkd zfs-import-cache zfs-mount zfs.target >/dev/null 2>&1 || true
umount /boot/efi2
CHROOT
chroot "$T" bash /tmp/chroot.sh
rm -f "$T/tmp/chroot.sh"

log "checks"
# shellcheck disable=SC2012  # kernel image names have no spaces or newlines
lsinitrd_bin=$(ls "$T"/boot/initrd.img-* | head -1)
chroot "$T" lsinitrd "/boot/$(basename "$lsinitrd_bin")" | grep -E "root.keyfile|zpool.cache|zfs.ko|crypttab" | awk '{print $NF}'
grep -m3 -E "linux.*root=ZFS=" "$T/boot/grub/grub.cfg"

log "EFI entries: one per disk, both before PXE"
# The second grub-install replaces the first disk's entry, so add it again.
efibootmgr -q -c -d "$(readlink -f "$DISK_A")" -p 1 -L "ubuntu (A)" -l '\EFI\ubuntu\shimx64.efi'
a=$(efibootmgr | grep -F "ubuntu (A)" | cut -c5-8)
# shellcheck disable=SC1003  # the last backslash is literal text in single quotes
b=$(efibootmgr | grep -F '\EFI\ubuntu-b\' | cut -c5-8)
rest=$(efibootmgr | sed -n 's/^BootOrder: //p' | tr ',' '\n' | grep -vxE "$a|$b" | paste -sd, -)
efibootmgr -q -o "$a,$b${rest:+,$rest}"

log "unmount and export"
umount -R -l "$T/run" "$T/sys" "$T/proc" "$T/dev"
umount "$T/boot/efi" "$T/boot"
zfs umount -a; zpool export rpool
for m in "${MAPS[@]}"; do cryptsetup close "$m"; done
mdadm --stop /dev/md/boot
log "done"
