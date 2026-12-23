# NixFleet network-switch backend options, Model B.
#
# This file sets the required state of one switch: VLANs, ports and LACP
# bonds. The nixfleet CLI reads `config.nixfleet.network`. `network status`
# compares this state with the live switch through the HTTP API. `network
# reconcile` writes the difference to a routeros switch (see
# cmd/nixfleet/internal/network):
#
#   - routeros: the RouterOS v7 REST API on the MikroTik switch itself.
#   - unifi: the UniFi Network controller (the UDM). The controller manages
#     many switches. Use `device` to select the switch by MAC address.
#
# This file does not build anything. It is a specification, like nixfleet.synology.
{ lib, ... }:
let
  inherit (lib) mkOption types;

  vlanType = types.submodule {
    options = {
      id = mkOption {
        type = types.ints.between 1 4094;
        description = "802.1Q VLAN ID.";
      };
      name = mkOption {
        type = types.str;
        default = "";
        description = "Label for humans. It is not compared with the switch.";
      };
    };
  };

  portType = types.submodule {
    options = {
      name = mkOption {
        type = types.str;
        example = "sfp-sfpplus1";
        description = ''
          Port name as the backend reports it. RouterOS uses the interface
          name (ether1, sfp-sfpplus1). UniFi uses "port<index>" (port1).
        '';
      };
      host = mkOption {
        type = types.str;
        default = "";
        example = "hs-2";
        description = "Fleet host cabled to this port. If set, status reports a link that is down.";
      };
      pvid = mkOption {
        type = types.ints.between 1 4094;
        default = 1;
        description = "Untagged (native) VLAN of the port.";
      };
      tagged = mkOption {
        type = types.listOf (types.ints.between 1 4094);
        default = [ ];
        example = [ 8 ];
        description = "VLANs the port carries tagged. Empty means an access port.";
      };
      mtu = mkOption {
        type = types.int;
        default = 0;
        example = 9000;
        description = "Expected MTU. 0 means do not check.";
      };
    };
  };

  bondType = types.submodule {
    options = {
      name = mkOption {
        type = types.str;
        example = "bond1";
        description = "Bond name. RouterOS uses the bonding interface name. UniFi uses \"lag<first port index>\".";
      };
      members = mkOption {
        type = types.listOf types.str;
        description = "Member port names.";
      };
    };
  };
in
{
  options.nixfleet.network = {
    enable = mkOption {
      type = types.bool;
      default = false;
      description = "Manage this host as a network switch over its HTTP API (Model B).";
    };
    vendor = mkOption {
      type = types.enum [
        "routeros"
        "unifi"
      ];
      default = "routeros";
      description = "API dialect: routeros (MikroTik REST) or unifi (UniFi Network controller).";
    };
    host = mkOption {
      type = types.str;
      default = "";
      example = "192.168.7.1";
      description = "API address: the MikroTik switch, or the UniFi controller.";
    };
    port = mkOption {
      type = types.int;
      default = 443;
      description = "API port.";
    };
    https = mkOption {
      type = types.bool;
      default = true;
      description = "Use HTTPS. Certificates are verified only when verifyTLS or caFile is set.";
    };
    verifyTLS = mkOption {
      type = types.bool;
      default = false;
      description = "Verify the API certificate with system trust (or caFile). Requires https = true.";
    };
    caFile = mkOption {
      type = types.str;
      default = "";
      description = "PEM CA bundle on the CLI machine. Enables verification. Requires https = true.";
    };
    user = mkOption {
      type = types.str;
      default = "";
      description = "API user. The password comes from --password-command or $NETWORK_PASSWORD, never from Nix.";
    };
    site = mkOption {
      type = types.str;
      default = "default";
      description = "UniFi site name. Ignored for routeros.";
    };
    device = mkOption {
      type = types.str;
      default = "";
      example = "e4:38:83:aa:bb:cc";
      description = "UniFi switch MAC address on the controller. Required for unifi.";
    };
    managementPort = mkOption {
      type = types.str;
      default = "";
      example = "ether1";
      description = ''
        Port or bond that carries management traffic to the switch API.
        `nixfleet network reconcile` refuses to change it, and it fails when this
        value is empty. `status` does not use it. Make sure that the value is
        correct: the CLI cannot find a wrong port.
      '';
    };
    vlans = mkOption {
      type = types.listOf vlanType;
      default = [ ];
      description = "VLANs that must exist on the switch.";
    };
    ports = mkOption {
      type = types.listOf portType;
      default = [ ];
      description = "Declared ports. Undeclared ports are shown but not checked.";
    };
    bonds = mkOption {
      type = types.listOf bondType;
      default = [ ];
      description = "LACP bonds (link aggregation groups) that must exist.";
    };
  };
}
