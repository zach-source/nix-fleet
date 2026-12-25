# NixFleet hyperscale node module
#
# Host prerequisites for a KubeVirt + LINSTOR/DRBD (Piraeus) storage worker,
# the HPE DL380 Gen9 "hs" hosts. Piraeus runs LINSTOR in the cluster. The host
# supplies ZFS, two zpools and kernel headers. Piraeus' drbd-module-loader
# builds DRBD against the running kernel.
#
# Disk layout:
#   - zpool `linstor`: mirror vdevs of the data disks, no mountpoint.
#     LINSTOR makes zvols in it. The LINSTOR storage pool is ZFS_THIN on
#     zpool `linstor`.
#   - zpool `scratch`: mirror vdevs, mounted at /var/lib/k0s. It holds
#     container images, emptyDir data and kubelet data. Dataset scratch/ate
#     is mounted at /var/lib/ate, the image and snapshot cache of the
#     Agent Substrate atelet.
#
# What it does:
#   - installs the distro zfsutils-linux and linux-headers-<running kernel>
#     (apt) if missing. This runs in preActivate, because the pool service
#     starts before postActivate and needs zpool.
#   - loads the zfs module now and at boot (modules-load.d)
#   - caps the ZFS ARC at arcMaxGiB (modprobe.d for boot, sysfs for now), so
#     the kubelet and the VMs keep their memory
#   - sets spl_panic_halt=1, so a failed ZFS assertion panics the kernel. With
#     kernel.panic set, the server then restarts. Without it, the server hangs
#     but looks healthy.
#   - labels the k8s node piraeus.io/satellite=true (runs a LINSTOR
#     satellite), piraeus.io/storage=true (gets a storage pool) and
#     nixfleet.io/hyperscale=true (kubelet --node-labels, via k0s.nix
#     extraKubeletArgs)
#   - with linstorEncrypted, puts LUKS2 below the disks of zpool `linstor`
#   - nixfleet-hyperscale-zpool.service creates each configured pool once.
#     It imports a pool that exists on the disks but not on the host. It
#     skips a pool that is already imported.
#
#   - nixfleet-zpool-health.timer writes "zpool health ok" or "zpool health bad:
#     <reason>" to the log every 10 minutes. A mirror hides a dead disk from
#     LINSTOR, so this line is the only sign. nix-fleet-hosts alerts on it.
#
# The pool service NEVER wipes anything. A listed disk that carries any
# filesystem, RAID, LVM, ZFS or partition signature (wipefs -n / blkid) makes
# the service fail before it touches any disk. Clear such a disk by hand
# first. Adding disks later does not extend an existing pool. Extend it by
# hand (zpool add <pool> mirror <disk> <disk>), then add them to the list.
#
# Usage:
#   imports = [ ../modules/hyperscale.nix ../modules/k0s.nix ];
#   nixfleet.modules.hyperscale = {
#     enable = true;
#     linstorMirrors = [ [ "/dev/disk/by-id/wwn-0xA" "/dev/disk/by-id/wwn-0xB" ] ];
#     scratchMirrors = [ [ "/dev/disk/by-id/wwn-0xC" "/dev/disk/by-id/wwn-0xD" ] ];
#   };
{
  config,
  lib,
  ...
}:

let
  cfg = config.nixfleet.modules.hyperscale;
  arcBytes = toString (cfg.arcMaxGiB * 1024 * 1024 * 1024);

  hasLinstor = cfg.linstorMirrors != [ ];
  hasScratch = cfg.scratchMirrors != [ ];
  hasPools = hasLinstor || hasScratch;
  isKairos = config.nixfleet.host.base == "kairos";
  # On immutable Kairos, the nixfleet1 ZFS patch is baked into the
  # nixfleet-hyperscale OCI image at build time rather than built via runtime
  # apt-get / DKMS / update-initramfs.
  zfsFixRuntime = cfg.zfsFix && !isKairos;

  script = "/usr/local/bin/nixfleet-hyperscale-zpool";
  luksScript = "/usr/local/bin/nixfleet-hyperscale-luks";
  healthScript = "/usr/local/bin/nixfleet-zpool-health";
  podsScript = "/usr/local/bin/nixfleet-hyperscale-pods";
  podsExt4 = hasScratch && cfg.podsExt4GiB > 0;
  linstorDisks = lib.concatLists cfg.linstorMirrors;
  mapped = d: if cfg.linstorEncrypted then "/dev/mapper/linstor-${baseNameOf d}" else d;
  linstorSpec = lib.escapeShellArgs (
    lib.concatMap (m: [ "mirror" ] ++ map mapped m) cfg.linstorMirrors
  );
  scratchSpec = lib.escapeShellArgs (lib.concatMap (m: [ "mirror" ] ++ m) cfg.scratchMirrors);

  execStarts = lib.concatStringsSep "\n" (
    lib.optionals hasScratch [
      "ExecStart=${script} scratch ${
        if cfg.scratchForController then "none" else "/var/lib/k0s"
      } ${scratchSpec}"
      (scratchDataset "ate" "/var/lib/ate")
    ]
    ++ lib.optional (hasScratch && cfg.scratchForController) (
      scratchDataset "containerd" "/var/lib/k0s/containerd"
    )
    ++ lib.optional (hasScratch && cfg.scratchForController && !podsExt4) (
      scratchDataset "pods" "/var/lib/k0s/kubelet/pods"
    )
    # If this fails, the pods use ZFS files again and the other pools still open.
    ++ lib.optional podsExt4 "ExecStart=-${podsScript} ${toString cfg.podsExt4GiB}"
    # A worker that already has pods keeps them in the top dataset. That is not an
    # error, because k0sworker requires this service. To convert it, stop k0s and
    # move the directory away.
    ++ lib.optionals (hasScratch && !cfg.scratchForController && !podsExt4) [
      (lib.replaceStrings [ "ExecStart=" ] [ "ExecStart=-" ] (
        scratchDataset "pods" "/var/lib/k0s/kubelet/pods"
      ))
    ]
    ++ lib.optionals (hasScratch && !podsExt4) [
      # Pod volumes are throwaway data. A flush to the disk pair takes 6 to 13 ms,
      # which made databases in CI jobs about 4 times slower.
      "ExecStart=-/sbin/zfs set sync=disabled scratch/pods"
    ]
    ++ lib.optionals hasScratch [
      # Without TRIM, the consumer NVMe drives of hs-6 became slow: 840 ms for a write
      # (2026-12-24). Hard disks ignore it.
      "ExecStart=-/sbin/zpool set autotrim=on scratch"
    ]
    ++ lib.optionals (hasScratch && cfg.scratchForController) [
      # Images can be downloaded again. On a worker, they are in the top dataset.
      "ExecStart=-/sbin/zfs set sync=disabled scratch/containerd"
    ]
    # Last, so that a failure here does not keep the scratch pool away.
    ++ lib.optional (
      hasLinstor && cfg.linstorEncrypted
    ) "ExecStart=${luksScript} ${lib.escapeShellArgs linstorDisks}"
    ++ lib.optional hasLinstor "ExecStart=${script} linstor none ${linstorSpec}"
  );

  # Refuse a mountpoint that holds data: a mount there hides the data.
  scratchDataset =
    name: mountpoint:
    "ExecStart=/bin/sh -c 'zfs list -H scratch/${name} >/dev/null 2>&1 || { rmdir ${mountpoint} 2>/dev/null; test ! -e ${mountpoint} && zfs create -o mountpoint=${mountpoint} scratch/${name}; }'";
in
{
  options.nixfleet.modules.hyperscale = {
    enable = lib.mkEnableOption "hyperscale node prerequisites (LINSTOR/DRBD on ZFS storage)";

    linstorMirrors = lib.mkOption {
      type = lib.types.listOf (lib.types.listOf lib.types.str);
      default = [ ];
      example = [
        [
          "/dev/disk/by-id/wwn-0xA"
          "/dev/disk/by-id/wwn-0xB"
        ]
      ];
      description = ''
        Mirror vdevs for zpool `linstor`. Each inner list is one mirror of
        /dev/disk/by-id paths. The pool has no mountpoint (-m none), because
        LINSTOR makes zvols in it. Empty creates nothing. Disks with any
        existing signature are refused, never wiped.
      '';
    };

    linstorEncrypted = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = ''
        Put LUKS2 below each disk of zpool `linstor`. The key file is
        /etc/luks/linstor.keyfile. The first activation makes it, so the system
        disks must be encrypted too. Without this file, the data on this host is
        lost, and only the replicas on other hosts are left. A pool that exists
        without LUKS is refused: destroy it and clear its disks by hand first.
      '';
    };

    scratchMirrors = lib.mkOption {
      type = lib.types.listOf (lib.types.listOf lib.types.str);
      default = [ ];
      example = [
        [
          "/dev/disk/by-id/wwn-0xC"
          "/dev/disk/by-id/wwn-0xD"
        ]
      ];
      description = ''
        Mirror vdevs (/dev/disk/by-id paths) for zpool `scratch`, mounted
        at /var/lib/k0s (container images, emptyDir and kubelet data). Empty
        creates nothing. Disks with any existing signature are refused,
        never wiped.
      '';
    };

    scratchForController = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = ''
        Set this on a k0s controller. The scratch pool then holds only
        /var/lib/k0s/containerd, /var/lib/k0s/kubelet/pods (emptyDir) and
        /var/lib/ate. The rest of /var/lib/k0s stays on the system disks, because it holds etcd, and a mount there hides it. k0s
        also starts if the scratch pool fails, so that etcd keeps its quorum.

        The pool service refuses a directory that has files. To convert a
        running controller, first stop k0s and move these directories.
      '';
    };

    podsExt4GiB = lib.mkOption {
      type = lib.types.ints.unsigned;
      default = 0;
      example = 600;
      description = ''
        Size in GiB of an ext4 volume for /var/lib/k0s/kubelet/pods. It is the
        sparse zvol scratch/pods-ext4. 0 keeps this directory on ZFS files.

        Kata writes each emptyDir to a large sparse file. If such a file is on
        ZFS, the deletion can panic the kernel (openzfs/zfs issue 17548).

        To convert a server, drain it, activate and restart it. The change
        occurs only when no pod has a volume mounted. The new volume is empty.
        The old data stays in the dataset scratch/pods, which is not mounted.
      '';
    };

    zfsFix = lib.mkEnableOption ''
      a ZFS build with our fix for the free_children() panic (openzfs/zfs issue
      20398). A service builds it with DKMS, and it starts at the next restart.
      "zfs version" shows the tag nixfleet1. Secure Boot must be off'';

    arcMaxGiB = lib.mkOption {
      type = lib.types.int;
      default = 32;
      description = ''
        Upper limit of the ZFS ARC in GiB. The cap keeps memory free for the
        kubelet and the VMs.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    nixfleet.files = {
      "/etc/modules-load.d/hyperscale.conf" = {
        mode = "0644";
        owner = "root";
        group = "root";
        text = ''
          # Managed by NixFleet hyperscale module — ZFS
          zfs
        '';
      };

      "/etc/modprobe.d/zfs-arc.conf" = {
        mode = "0644";
        owner = "root";
        group = "root";
        text = ''
          # Managed by NixFleet hyperscale module — ZFS ARC cap (${toString cfg.arcMaxGiB} GiB)
          options zfs zfs_arc_max=${arcBytes}
        '';
      };

      # At boot, after the root pool is imported. In modprobe.d it would need a new
      # initramfs, and an assertion at that import would start a restart loop.
      "/etc/tmpfiles.d/nixfleet-spl-panic-halt.conf" = {
        mode = "0644";
        owner = "root";
        group = "root";
        text = ''
          # Managed by NixFleet hyperscale module
          w /sys/module/spl/parameters/spl_panic_halt - - - - 1
        '';
      };

      # /var/log is a ZFS dataset. Without this order, journald opens its files
      # before the mount, and journalctl shows nothing after a boot.
      "/etc/systemd/system/systemd-journal-flush.service.d/10-zfs-mount.conf" = {
        mode = "0644";
        owner = "root";
        group = "root";
        text = ''
          # Managed by NixFleet hyperscale module
          [Unit]
          After=zfs-mount.service
        '';
      };
    }
    # /var/lib/k0s must be the scratch pool before the kubelet or the kubevirt
    # bind writes to it. Before= in the pool unit orders a boot only. These
    # drop-ins also order a first activation.
    // lib.optionalAttrs hasScratch (
      lib.genAttrs
        (
          if cfg.scratchForController then
            [
              "/etc/systemd/system/k0scontroller.service.d/10-hyperscale-zpool.conf"
              "/etc/systemd/system/nixfleet-kubevirt-kubelet-bind.service.d/10-hyperscale-zpool.conf"
            ]
          else
            [
              "/etc/systemd/system/k0sworker.service.d/10-hyperscale-zpool.conf"
              "/etc/systemd/system/nixfleet-kubevirt-kubelet-bind.service.d/10-hyperscale-zpool.conf"
            ]
        )
        (_: {
          mode = "0644";
          owner = "root";
          group = "root";
          text = ''
            # Managed by NixFleet hyperscale module
            [Unit]
            ${if cfg.scratchForController then "Wants" else "Requires"}=nixfleet-hyperscale-zpool.service
            After=nixfleet-hyperscale-zpool.service
          '';
        })
    )
    // lib.optionalAttrs hasPools {
      "${healthScript}" = {
        mode = "0755";
        owner = "root";
        group = "root";
        text = ''
          #!/bin/bash
          # Usage: nixfleet-zpool-health <pool>...
          # Writes one line about all pools. The named pools must exist.
          bad=
          for p in "$@"; do
            zpool list -H "$p" >/dev/null 2>&1 || bad+=" $p is missing;"
          done
          status=$(zpool status -x 2>&1)
          if [ "$status" != "all pools are healthy" ]; then
            # The pool, its state, and each disk that is not ONLINE or has errors.
            bad+=$(awk '$1=="pool:" || $1=="state:" {printf " %s %s;", $1, $2}
              NF>=5 && $1!="NAME" && $3 ~ /^[0-9]/ && ($2!="ONLINE" || $3!="0" || $4!="0" || $5!="0") {
                printf " %s %s read=%s write=%s checksum=%s;", $1, $2, $3, $4, $5}' <<<"$status")
            bad=''${bad:- $(head -1 <<<"$status")}
          fi
          if [ -n "$bad" ]; then echo "zpool health bad:$bad"; else echo "zpool health ok"; fi
        '';
      };
      "${script}" = {
        mode = "0755";
        owner = "root";
        group = "root";
        text = ''
          #!/bin/bash
          # Usage: nixfleet-hyperscale-zpool <pool> <mountpoint|none> <vdev spec...>
          # Example spec: mirror /dev/disk/by-id/a /dev/disk/by-id/b mirror ...
          set -euo pipefail

          pool="$1"
          mountpoint="$2"
          shift 2

          # Already imported: nothing to do, and never touch the disks again.
          if zpool list -H "$pool" >/dev/null 2>&1; then
            echo "hyperscale: zpool $pool exists, skipping"
            exit 0
          fi

          # The pool exists on the disks but is not imported. The LUKS devices
          # open after the import at boot, so this is normal for zpool linstor.
          case "$*" in */dev/mapper/*) from="-d /dev/mapper -o cachefile=none" ;; *) from= ;; esac
          if zpool import -N $from "$pool" >/dev/null 2>&1; then
            zfs mount -a
            echo "hyperscale: imported existing zpool $pool"
            exit 0
          fi

          # Check every disk before changing any of them. Ask blkid only for real
          # signatures: for a partition, it always prints the partition entry.
          for d in "$@"; do
            [ "$d" = mirror ] && continue
            [ -b "$d" ] || { echo "hyperscale: $d is not a block device" >&2; exit 1; }
            if [ -n "$(wipefs -n "$d")" ] || [ -n "$(blkid -p -o value -s TYPE -s PTTYPE "$d")" ]; then
              echo "hyperscale: $d has an existing signature, refusing (clear it by hand):" >&2
              wipefs -n "$d" >&2 || true
              exit 1
            fi
          done

          zpool create -o ashift=12 -O compression=lz4 -O atime=off -O xattr=sa \
            -O acltype=posixacl -m "$mountpoint" ''${from:+-o cachefile=none} "$pool" "$@"
          echo "hyperscale: created zpool $pool on $*"
        '';
      };
    }
    // lib.optionalAttrs podsExt4 {
      "${podsScript}" = {
        mode = "0755";
        owner = "root";
        group = "root";
        text = ''
          #!/bin/bash
          # Usage: nixfleet-hyperscale-pods <GiB>
          # Mounts the ext4 zvol scratch/pods-ext4 at /var/lib/k0s/kubelet/pods.
          set -euo pipefail
          pods=/var/lib/k0s/kubelet/pods
          dev=/dev/zvol/scratch/pods-ext4

          fs=$(findmnt -nro FSTYPE --mountpoint "$pods" | tail -n1 || true)
          if [ "$fs" = ext4 ]; then exit 0; fi
          # Each running pod has a mount here. A new mount would hide its data.
          # The kubevirt bind comes later at boot, so its mount shows a running server.
          if grep -q " $pods/" /proc/self/mountinfo || mountpoint -q /var/lib/kubelet/pods; then
            echo "hyperscale: $pods changes to ext4 at the next restart"
            exit 0
          fi

          # Pod volumes are throwaway data, so do not wait for each flush.
          zfs list -H scratch/pods-ext4 >/dev/null 2>&1 ||
            zfs create -s -V "$1G" -o sync=disabled scratch/pods-ext4
          udevadm settle
          for _ in $(seq 30); do [ -b "$dev" ] && break; sleep 1; done
          # Clean is 0 and repaired is 1. If not, format it: the data is throwaway.
          e2fsck -p "$dev" || [ $? = 1 ] || mkfs.ext4 -q -F -m 0 -E nodiscard -L pods "$dev"

          if zfs list -H scratch/pods >/dev/null 2>&1; then
            zfs set canmount=noauto scratch/pods
          fi
          if mountpoint -q "$pods"; then umount "$pods"; fi
          mkdir -p "$pods"
          mount -t ext4 -o noatime,discard "$dev" "$pods"
          # The kubelet takes each directory here for a pod.
          rmdir "$pods/lost+found" 2>/dev/null || true
          echo "hyperscale: $pods is on ext4"
        '';
      };
    }
    // lib.optionalAttrs zfsFixRuntime {
      "/usr/local/bin/nixfleet-zfs-fix" = {
        mode = "0755";
        owner = "root";
        group = "root";
        text = builtins.readFile ./hyperscale/zfs-fix.sh;
      };
      "/etc/nixfleet/zfs-free-children.patch" = {
        mode = "0644";
        owner = "root";
        group = "root";
        text = builtins.readFile ./hyperscale/zfs-free-children.patch;
      };
    }
    // lib.optionalAttrs (hasLinstor && cfg.linstorEncrypted) {
      "${luksScript}" = {
        mode = "0755";
        owner = "root";
        group = "root";
        text = ''
          #!/bin/bash
          # Usage: nixfleet-hyperscale-luks <disk>...
          # Opens each disk as /dev/mapper/linstor-<name>. Formats blank disks.
          set -euo pipefail
          key=/etc/luks/linstor.keyfile

          # Check every disk before changing any of them.
          blank=()
          present=()
          luks=0
          for d in "$@"; do
            if [ ! -b "$d" ]; then
              echo "hyperscale: $d is not a block device" >&2
              continue
            fi
            present+=("$d")
            if cryptsetup isLuks "$d"; then
              luks=1
            elif [ -n "$(wipefs -n "$d")" ] || [ -n "$(blkid -p -o value -s TYPE -s PTTYPE "$d")" ]; then
              echo "hyperscale: $d has an existing signature, refusing (clear it by hand):" >&2
              wipefs -n "$d" >&2 || true
              exit 1
            else
              blank+=("$d")
            fi
          done

          # A dead disk must not keep a mirrored pool away after a reboot. But a
          # new pool needs all its disks.
          if [ "''${#present[@]}" != "$#" ] && [ "$luks" = 0 ]; then exit 1; fi

          if [ ! -s "$key" ]; then
            [ "$luks" = 0 ] || { echo "hyperscale: $key is missing, but LUKS disks exist" >&2; exit 1; }
            install -d -m 0700 /etc/luks
            (umask 077; head -c 64 /dev/urandom > "$key.new")
            sync "$key.new"
            mv "$key.new" "$key"
          fi

          # AES-256 (XTS uses two 256-bit keys) and SHA-512, as in NSA CNSA 2.0. Do
          # not rely on the cryptsetup defaults, which use SHA-256.
          # The key is 64 random bytes, so a slow PBKDF adds no security.
          for d in "''${blank[@]}"; do
            cryptsetup luksFormat -q --type luks2 --sector-size 4096 \
              --cipher aes-xts-plain64 --key-size 512 --hash sha512 \
              --pbkdf pbkdf2 --pbkdf-force-iterations 1000 --key-file "$key" "$d"
          done
          for d in "''${present[@]}"; do
            name="linstor-$(basename "$d")"
            [ -e "/dev/mapper/$name" ] || cryptsetup open --key-file "$key" "$d" "$name" ||
              echo "hyperscale: cannot open $d" >&2
          done
          udevadm settle
        '';
      };
    };

    nixfleet.systemd.units = lib.mkIf (hasPools || zfsFixRuntime) (
      lib.optionalAttrs zfsFixRuntime {
        # At each boot too, because a new kernel or package can bring the Ubuntu module back.
        "nixfleet-zfs-fix.service" = {
          enabled = true;
          text = ''
            [Unit]
            Description=Build ZFS with the fix for the free_children() panic
            Wants=network-online.target
            After=network-online.target

            [Service]
            Type=oneshot
            RemainAfterExit=yes
            ExecStart=/usr/local/bin/nixfleet-zfs-fix /etc/nixfleet/zfs-free-children.patch nixfleet1
            TimeoutStartSec=3600
            Nice=19
            IOSchedulingClass=idle
            CPUQuota=800%

            [Install]
            WantedBy=multi-user.target
          '';
        };
      }
      // lib.optionalAttrs hasPools {
        "nixfleet-hyperscale-zpool.service" = {
          enabled = true;
          text = ''
            [Unit]
            Description=Create ZFS pools (linstor, scratch) on hyperscale data disks
            After=local-fs.target systemd-udev-settle.service zfs-import.target
            # The pools must exist before the kubelet starts.
            Before=k0sworker.service k0scontroller.service

            [Service]
            Type=oneshot
            RemainAfterExit=yes
            ${execStarts}

            [Install]
            WantedBy=multi-user.target
          '';
        };
        "nixfleet-zpool-health.service" = {
          # Only the timer starts it.
          enabled = false;
          text = ''
            [Unit]
            Description=Write the state of the ZFS pools to the log

            [Service]
            Type=oneshot
            ExecStart=${healthScript} ${
              lib.concatStringsSep " " (lib.optional hasScratch "scratch" ++ lib.optional hasLinstor "linstor")
            }
            TimeoutStartSec=60
          '';
        };
        "nixfleet-zpool-health.timer" = {
          enabled = true;
          text = ''
            [Unit]
            Description=Schedule for the ZFS pool check

            [Timer]
            OnCalendar=*:0/10
            RandomizedDelaySec=60

            [Install]
            WantedBy=timers.target
          '';
        };
      }
    );

    nixfleet.k0s.worker.extraKubeletArgs = [
      "--node-labels=piraeus.io/satellite=true,piraeus.io/storage=true,nixfleet.io/hyperscale=true"
    ];

    nixfleet.hooks.preActivate = ''
      # --- hyperscale prerequisites (NixFleet hyperscale module) ---
      ${lib.optionalString (config.nixfleet.host.base != "kairos") ''
        # Distro packages, so ZFS integrates with the host udev/systemd and the
        # headers match the running kernel. Match "ii" to require a full install.
        for pkg in zfsutils-linux "linux-headers-$(uname -r)"${lib.optionalString cfg.linstorEncrypted " cryptsetup-bin"}; do
          if ! dpkg -l "$pkg" 2>/dev/null | grep -q '^ii'; then
            echo "hyperscale: installing $pkg"
            DEBIAN_FRONTEND=noninteractive apt-get install -y "$pkg" \
              || echo "hyperscale: WARNING apt-get install $pkg failed"
          fi
        done
      ''}

      modprobe zfs 2>/dev/null || echo "hyperscale: WARNING modprobe zfs failed"
      echo ${arcBytes} > /sys/module/zfs/parameters/zfs_arc_max 2>/dev/null \
        || echo "hyperscale: WARNING could not set zfs_arc_max"
    '';

    nixfleet.hooks.postActivate = ''
      # --- ZFS (NixFleet hyperscale module) ---
      echo 1 > /sys/module/spl/parameters/spl_panic_halt 2>/dev/null \
        || echo "hyperscale: WARNING could not set spl_panic_halt"
    '';
  };
}
