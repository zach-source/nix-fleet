#!/bin/bash
# Usage: nixfleet-zfs-fix <patch> <tag>
# Builds the ZFS source of Ubuntu with the patch, for the next boot. DKMS builds it
# again for each new kernel. If a build fails, the module of the kernel package stays.
#
# To start with the Ubuntu module: press e in the GRUB menu and add ".ubuntu-zfs" to the
# name of the initrd. To remove the fix: dkms remove zfs/VERSION --all, update-initramfs -u.
set -euo pipefail
patch=$1 tag=$2
k=$(uname -r)
export DEBIAN_FRONTEND=noninteractive

# Before the package, because its installation writes a new initrd.
if [ ! -e "/boot/initrd.img-$k.ubuntu-zfs" ] && [[ $(modinfo -k "$k" -F version zfs) != *"$tag" ]]; then
  cp "/boot/initrd.img-$k" "/boot/initrd.img-$k.ubuntu-zfs"
fi

if ! dpkg-query -W -f '${db:Status-Status}' zfs-dkms 2>/dev/null | grep -qx installed; then
  # Old package lists name versions that the mirror no longer has (404).
  apt-get -o DPkg::Lock::Timeout=600 update -q
  apt-get -o DPkg::Lock::Timeout=600 install -y --no-install-recommends \
    "zfs-dkms=$(dpkg-query -W -f '${Version}' zfsutils-linux)" "linux-headers-$k"
fi
# A new package replaces the patched source.
apt-mark hold zfs-dkms >/dev/null

v=$(dpkg-query -W -f '${Version}' zfs-dkms)
v=${v%%-*}
src=/usr/src/zfs-$v
if ! grep -q "^Release:.*$tag\$" "$src/META"; then
  patch -d "$src" -p1 --dry-run <"$patch" >/dev/null
  patch -d "$src" -p1 <"$patch"
  # "zfs version" then shows the tag.
  sed -i "s/^\(Release:.*\)$/\1$tag/" "$src/META"
fi

fixed() { [[ $(modinfo -k "$k" -F version zfs) == *"$tag" ]]; }
if ! fixed; then
  dkms build "zfs/$v" -k "$k" --force
  dkms install "zfs/$v" -k "$k" --force
  fixed
  update-initramfs -u -k "$k"
fi
if [[ $(</sys/module/zfs/version) == *"$tag" ]]; then
  echo "zfs-fix: $tag is active"
else
  echo "zfs-fix: $tag is ready and starts at the next restart"
fi
