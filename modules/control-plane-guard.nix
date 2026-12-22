# Only one k0s control-plane node can be down at a time.
#
# etcd with three members keeps quorum when one member is down. With two down,
# the API stops. Each activation takes a cluster-wide lock before it changes the
# host, and drops it when the node is healthy again. `nixfleet reboot` and
# `nixfleet os-update` take the same lock before they schedule a reboot.
#
# The lock is on the host, so it also covers pull mode and parallel applies.
# It does not cover a manual `reboot`. Before a manual reboot, run:
#   sudo nixfleet-cp-guard acquire reboot && sudo reboot
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.nixfleet.controlPlaneGuard;
  members = lib.concatStringsSep " " (lib.mapAttrsToList (n: a: "${n}=${a}") cfg.members);
  text = builtins.replaceStrings [ "@members@" ] [ members ] (
    builtins.readFile ./control-plane-guard/guard.sh
  );
  # The hooks use the store path, because the first activation runs preActivate
  # before it installs /usr/local/sbin/nixfleet-cp-guard.
  guard = "${pkgs.writeText "nixfleet-cp-guard" text}";
in
{
  options.nixfleet.controlPlaneGuard = {
    enable = lib.mkEnableOption "the rule that only one control-plane node can be down at a time";
    members = lib.mkOption {
      type = lib.types.attrsOf lib.types.str;
      default = { };
      example = {
        node-a = "192.0.2.1";
        node-b = "192.0.2.2";
        node-c = "192.0.2.3";
      };
      description = "All control-plane nodes: Kubernetes node name (the short hostname) to IP address.";
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = builtins.length (builtins.attrNames cfg.members) >= 3;
        message = "nixfleet.controlPlaneGuard: etcd needs at least three members before one can go down.";
      }
    ];

    nixfleet.files."/usr/local/sbin/nixfleet-cp-guard" = {
      mode = "0755";
      owner = "root";
      group = "root";
      inherit text;
    };

    nixfleet.hooks.preActivate = lib.mkBefore ''
      bash ${guard} acquire
    '';
    nixfleet.hooks.postActivate = lib.mkAfter ''
      bash ${guard} release
    '';

    # After a reboot this unit drops the lock when the node is healthy.
    nixfleet.systemd.units."nixfleet-cp-guard-release.service" = {
      enabled = true;
      text = ''
        [Unit]
        Description=Release the NixFleet control-plane lock after a reboot
        ConditionPathExists=/var/lib/nixfleet/cp-guard.reboot
        After=k0scontroller.service network-online.target
        Wants=network-online.target

        [Service]
        Type=oneshot
        ExecStart=/usr/local/sbin/nixfleet-cp-guard release
        Restart=on-failure
        RestartSec=30

        [Install]
        WantedBy=multi-user.target
      '';
    };
  };
}
