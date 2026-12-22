# Daily encrypted backup of the k0s control plane to an NFS export.
#
# Enable this on every controller, with a different onCalendar on each. Each
# host writes its own files to <nfs>/k0s/<host>/, so the backups do not depend
# on one host. A successful run logs "k0s backup ok:". Alert when that is absent.
#
# Restore (on a controller with k0s stopped and no /var/lib/k0s data):
#   age -d -i <admin key file> k0s-<time>.tar.gz.age > backup.tar.gz
#   k0s restore backup.tar.gz
# Then start k0s there, and join the other controllers as new members.
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.nixfleet.k0sBackup;
in
{
  options.nixfleet.k0sBackup = {
    enable = lib.mkEnableOption "a scheduled, encrypted k0s backup to an NFS export";
    nfs = lib.mkOption {
      type = lib.types.str;
      example = "192.0.2.10:/volume1/backup";
      description = "NFS export for the backups. It is mounted only during a backup.";
    };
    recipients = lib.mkOption {
      type = lib.types.nonEmptyListOf (lib.types.strMatching "age1[a-z0-9]+");
      description = "age public keys that can decrypt the backups.";
    };
    onCalendar = lib.mkOption {
      type = lib.types.str;
      default = "*-*-* 02:00:00 UTC";
      description = "systemd calendar expression for the backup.";
    };
    keep = lib.mkOption {
      type = lib.types.ints.positive;
      default = 30;
      description = "Number of backups to keep for this host.";
    };
  };

  config = lib.mkIf cfg.enable {
    nixfleet.files."/usr/local/sbin/nixfleet-k0s-backup" = {
      mode = "0755";
      owner = "root";
      group = "root";
      text = builtins.readFile ./k0s-backup/backup.sh;
    };

    nixfleet.systemd.units."nixfleet-k0s-backup.service" = {
      # Only the timer starts it. An apply installs the file and starts nothing.
      enabled = false;
      text = ''
        [Unit]
        Description=Encrypted k0s backup to the NAS
        After=k0scontroller.service network-online.target
        Wants=network-online.target
        # Three attempts, then wait for the next timer.
        StartLimitIntervalSec=2h
        StartLimitBurst=3

        [Service]
        Type=oneshot
        Environment=NFS=${cfg.nfs}
        Environment="RECIPIENTS=${lib.concatStringsSep " " cfg.recipients}"
        Environment=KEEP=${toString cfg.keep}
        Environment=MNT=/run/nixfleet-k0s-backup
        Environment=AGE=${pkgs.age}/bin/age
        Environment=MOUNT_NFS=${pkgs.nfs-utils}/bin/mount.nfs4
        ExecStart=/usr/local/sbin/nixfleet-k0s-backup
        RuntimeDirectory=nixfleet-k0s-backup
        PrivateMounts=yes
        PrivateTmp=yes
        Nice=19
        IOSchedulingClass=idle
        TimeoutStartSec=30min
        Restart=on-failure
        RestartSec=10min
      '';
    };

    nixfleet.systemd.units."nixfleet-k0s-backup.timer" = {
      enabled = true;
      text = ''
        [Unit]
        Description=Schedule for the encrypted k0s backup

        [Timer]
        OnCalendar=${cfg.onCalendar}
        Persistent=true

        [Install]
        WantedBy=timers.target
      '';
    };
  };
}
