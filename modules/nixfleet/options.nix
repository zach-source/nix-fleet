# NixFleet module options
# Defines the schema for nixfleet.* configuration options
{
  config,
  lib,
  pkgs,
  ...
}:

with lib;

let
  # File definition type
  fileType = types.submodule (
    { name, ... }:
    {
      options = {
        text = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Text content of the file";
        };

        source = mkOption {
          type = types.nullOr types.path;
          default = null;
          description = "Path to source file";
        };

        mode = mkOption {
          type = types.str;
          default = "0644";
          description = "File permissions (octal)";
        };

        owner = mkOption {
          type = types.str;
          default = "root";
          description = "File owner";
        };

        group = mkOption {
          type = types.str;
          default = "root";
          description = "File group";
        };

        restartUnits = mkOption {
          type = types.listOf types.str;
          default = [ ];
          description = "Systemd units to restart when this file changes";
        };
      };
    }
  );

  # Systemd unit type
  unitType = types.submodule (
    { name, ... }:
    {
      options = {
        text = mkOption {
          type = types.str;
          description = "Unit file content";
        };

        enabled = mkOption {
          type = types.bool;
          default = true;
          description = "Whether the unit should be enabled";
        };
      };
    }
  );

  # User type
  userType = types.submodule (
    { name, ... }:
    {
      options = {
        system = mkOption {
          type = types.bool;
          default = false;
          description = "Whether this is a system user";
        };

        uid = mkOption {
          type = types.nullOr types.int;
          default = null;
          description = "User ID (null for auto-assign)";
        };

        group = mkOption {
          type = types.str;
          default = name;
          description = "Primary group";
        };

        extraGroups = mkOption {
          type = types.listOf types.str;
          default = [ ];
          description = "Additional groups";
        };

        home = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Home directory";
        };

        createHome = mkOption {
          type = types.bool;
          default = false;
          description = "Whether to create the home directory";
        };

        shell = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Login shell";
        };

        description = mkOption {
          type = types.str;
          default = "";
          description = "User description (GECOS)";
        };
      };
    }
  );

  # Group type
  groupType = types.submodule (
    { name, ... }:
    {
      options = {
        gid = mkOption {
          type = types.nullOr types.int;
          default = null;
          description = "Group ID (null for auto-assign)";
        };

        system = mkOption {
          type = types.bool;
          default = false;
          description = "Whether this is a system group";
        };
      };
    }
  );

  # Directory type
  directoryType = types.submodule (
    { name, ... }:
    {
      options = {
        mode = mkOption {
          type = types.str;
          default = "0755";
          description = "Directory permissions (octal)";
        };

        owner = mkOption {
          type = types.str;
          default = "root";
          description = "Directory owner";
        };

        group = mkOption {
          type = types.str;
          default = "root";
          description = "Directory group";
        };
      };
    }
  );

  # Secret type (age-encrypted secrets)
  secretType = types.submodule (
    { name, ... }:
    {
      options = {
        source = mkOption {
          type = types.path;
          description = "Path to the age-encrypted secret file";
        };

        path = mkOption {
          type = types.str;
          description = "Destination path on the host";
        };

        owner = mkOption {
          type = types.str;
          default = "root";
          description = "File owner";
        };

        group = mkOption {
          type = types.str;
          default = "root";
          description = "File group";
        };

        mode = mkOption {
          type = types.str;
          default = "0400";
          description = "File permissions (octal)";
        };

        restartUnits = mkOption {
          type = types.listOf types.str;
          default = [ ];
          description = "Systemd units to restart when this secret changes";
        };
      };
    }
  );

  # Health check type
  healthCheckType = types.submodule (
    { name, ... }:
    {
      options = {
        type = mkOption {
          type = types.enum [
            "command"
            "http"
            "tcp"
          ];
          description = "Type of health check";
        };

        command = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Command to run (for command type)";
        };

        url = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "URL to check (for http type)";
        };

        host = mkOption {
          type = types.str;
          default = "localhost";
          description = "Host to connect to (for tcp type)";
        };

        port = mkOption {
          type = types.nullOr types.int;
          default = null;
          description = "Port to connect to (for tcp type)";
        };

        expectedStatus = mkOption {
          type = types.int;
          default = 200;
          description = "Expected HTTP status code";
        };

        timeout = mkOption {
          type = types.int;
          default = 30;
          description = "Timeout in seconds";
        };

        interval = mkOption {
          type = types.int;
          default = 10;
          description = "Check interval in seconds";
        };
      };
    }
  );

in
{
  # `assertions` and `warnings` are deliberately NOT declared here. nixos and
  # nix-darwin declare both themselves, and a second declaration is a hard
  # evaluation error, so declaring them in the shared options file breaks every
  # host on those two backends. They live in ./assertions.nix, imported only by
  # the backend that has no platform module to supply them.

  options.nixfleet = {
    # Host identification
    host = {
      name = mkOption {
        type = types.str;
        description = "Host name";
      };

      base = mkOption {
        type = types.enum [
          "ubuntu"
          "kairos"
          "nixos"
          "darwin"
          "dgx"
          "synology"
          "network"
        ];
        description = ''
          Base OS type.

          'dgx' is DGX OS, NVIDIA's Ubuntu derivative (DGX Spark and friends).
          It deploys exactly like 'ubuntu' — same apt, systemd and filesystem
          layout — and packages, files, users and units are all managed
          normally. What it does not get is OS updates: NixFleet never runs
          apt upgrade or a release upgrade on a DGX host.

          That is a choice about ownership, not a claim that apt is unsafe
          there. NVIDIA documents DGX Dashboard as the primary and recommended
          update path, and a full manual update is two halves — apt for the OS,
          fwupdmgr for firmware. NixFleet has no firmware story, so it would
          only ever do half the job while racing the dashboard for the same
          packages. See docs.nvidia.com/dgx/dgx-spark/os-and-component-update.

          'kairos' is an immutable Ubuntu-based Kairos OS image upgraded
          atomically via OCI images (`kairos-agent`). It uses the Ubuntu backend
          for Nix closures, systemd units, files, and boot-time secrets
          decryption, but `nixfleet.apt` is forbidden and APT reconciliation
          is skipped at activation time.

          'synology' hosts are managed via the DSM API (Model B), not SSH.
          'network' hosts are switches managed over their HTTP API (Model B).
        '';
      };

      addr = mkOption {
        type = types.str;
        description = "Host address (IP or hostname)";
      };
    };

    # Packages to install
    packages = mkOption {
      type = types.listOf types.package;
      default = [ ];
      description = "Packages to install via Nix profile";
    };

    # Declarative APT package management (Ubuntu hosts only).
    #
    # Complements nixfleet.packages (Nix profile) for things that must live in
    # the host's native package set — kernel/DKMS modules, GPU userspace (ROCm),
    # drivers, anything that has to integrate with the distro. The Ubuntu backend
    # reconciles these in the activation script; the NixOS/Darwin backends ignore
    # them. Reconciliation is drift-only: apt is touched solely when a declared
    # package is missing/present-but-should-be-absent/not-held.
    apt = {
      packages = mkOption {
        type = types.listOf types.str;
        default = [ ];
        example = [
          "nfs-common"
          "rocm-smi"
        ];
        description = "APT packages to ensure are installed.";
      };

      absent = mkOption {
        type = types.listOf types.str;
        default = [ ];
        example = [ "snapd" ];
        description = "APT packages to ensure are removed.";
      };

      hold = mkOption {
        type = types.listOf types.str;
        default = [ ];
        example = [ "linux-image-generic" ];
        description = "APT packages to mark held (apt-mark hold) so upgrades skip them.";
      };
    };

    safeActivationPaths = mkOption {
      type = types.bool;
      default = false;
      description = ''
        Reject symlinks and non-root-owned or group/world-writable ancestors
        for Ubuntu managed files/directories and Darwin managed directories.
        Enable after migrating paths that intentionally traverse symlinks or
        user-owned trees. False preserves legacy behavior, including its risk
        of privileged writes through user-controlled paths.
      '';
    };

    # Managed files
    files = mkOption {
      type = types.attrsOf fileType;
      default = { };
      description = "Files to manage under /etc or other locations";
    };

    # Systemd units
    systemd = {
      units = mkOption {
        type = types.attrsOf unitType;
        default = { };
        description = "Systemd unit files to manage";
      };
    };

    # Users
    users = mkOption {
      type = types.attrsOf userType;
      default = { };
      description = "Users to manage";
    };

    # Groups
    groups = mkOption {
      type = types.attrsOf groupType;
      default = { };
      description = "Groups to manage";
    };

    # Directories
    directories = mkOption {
      type = types.attrsOf directoryType;
      default = { };
      description = "Directories to create and manage";
    };

    # Health checks
    state.trackManagedFiles = mkOption {
      type = types.bool;
      default = false;
      description = "Record immutable managed-file baselines after apply and rollback on Ubuntu/DGX, NixOS and Darwin. Changes drift monitoring; opt in per host.";
    };

    healthChecks = mkOption {
      type = types.attrsOf healthCheckType;
      default = { };
      description = "Health checks to run after activation";
    };

    # Secrets (age-encrypted)
    secrets = {
      # Secret definitions
      items = mkOption {
        type = types.attrsOf secretType;
        default = { };
        description = "Age-encrypted secrets to deploy";
      };

      # Decryption mode: use SSH host key (recommended) or explicit age key
      mode = mkOption {
        type = types.enum [
          "ssh-host-key"
          "age-key"
        ];
        default = "ssh-host-key";
        description = ''
          How to derive the age decryption identity:
          - ssh-host-key: Derive from SSH host ed25519 key (recommended, no manual key management)
          - age-key: Use an explicit age private key file
        '';
      };

      # Path to SSH host key (for ssh-host-key mode)
      sshHostKeyPath = mkOption {
        type = types.path;
        default = "/etc/ssh/ssh_host_ed25519_key";
        description = "Path to SSH host ed25519 private key (used when mode = ssh-host-key)";
      };

      # Path to age key (for age-key mode, backward compatible)
      ageKeyPath = mkOption {
        type = types.nullOr types.path;
        default = null;
        description = "Path to age private key file (used when mode = age-key)";
      };

      # Directory where decrypted secrets are stored
      secretsDir = mkOption {
        type = types.path;
        default = "/run/nixfleet-secrets";
        description = "Directory where decrypted secrets are stored";
      };
    };

    # Backward compatibility alias
    ageKeyPath = mkOption {
      type = types.nullOr types.str;
      default = null;
      description = "DEPRECATED: Use secrets.ageKeyPath instead";
    };

    # Hooks
    hooks = {
      preActivate = mkOption {
        type = types.lines;
        default = "";
        description = "Script to run before activation";
      };

      postActivate = mkOption {
        type = types.lines;
        default = "";
        description = "Script to run after activation";
      };
    };

    # Pull Mode - GitOps-style self-updating deployments
    mutationLockTimeout = mkOption {
      type = types.ints.unsigned;
      default = 0;
      description = "Seconds to wait for the shared activation/profile lock. Zero disables it. All writers must opt in; stale locks require operator recovery.";
    };

    pullMode = {
      verifyDeployment = mkOption {
        type = types.bool;
        default = false;
        description = "Gate pull activation on local preflight and configured health before recording a successful revision.";
      };
      enable = mkEnableOption "pull-based deployment mode";

      repoURL = mkOption {
        type = types.str;
        default = "";
        description = "Git repository URL (SSH format: git@github.com:org/repo.git)";
        example = "git@github.com:myorg/nix-fleet-hosts.git";
      };

      branch = mkOption {
        type = types.str;
        default = "main";
        description = "Git branch to track";
      };

      sshKeyPath = mkOption {
        type = types.str;
        default = "/run/nixfleet-secrets/github-deploy-key";
        description = "Path to SSH key for Git access";
      };

      interval = mkOption {
        type = types.str;
        default = "15min";
        description = "Pull interval (systemd timer format)";
      };

      retryFailedApply = mkOption {
        type = types.bool;
        default = false;
        description = "Track successful activation commits so initial and failed deployments are retried. Opt in to change legacy checkout-based skipping.";
      };

      applyOnBoot = mkOption {
        type = types.bool;
        default = true;
        description = "Apply configuration on boot";
      };

      repoPath = mkOption {
        type = types.str;
        default = "/var/lib/nixfleet/repo";
        description = "Local path to clone repository";
      };

      webhook = {
        url = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Webhook URL for status notifications";
        };

        secret = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Legacy inline webhook secret (public in Nix store); migrate to secretFile.";
        };
        secretFile = mkOption {
          type = types.nullOr (
            types.addCheck types.str (
              path: hasPrefix "/" path && !(hasPrefix "/nix/store/" path) && !(builtins.hasContext path)
            )
          );
          default = null;
          apply =
            path:
            assert lib.assertMsg (
              path == null || config.nixfleet.pullMode.webhook.secret == null
            ) "pullMode.webhook.secret and secretFile are mutually exclusive";
            path;
          description = "Absolute runtime path to a root-only webhook key; bytes are used verbatim. Requires a nixfleet binary with pull-mode webhook-signature support. Mutually exclusive with secret.";
        };
      };

      homeManager = {
        enable = mkEnableOption "home-manager integration in pull mode";

        user = mkOption {
          type = types.str;
          default = "";
          description = "Username to run home-manager as";
        };

        dotfilesPath = mkOption {
          type = types.str;
          default = "";
          description = "Path to dotfiles repository on the host";
        };

        branch = mkOption {
          type = types.str;
          default = "main";
          description = "Branch to track for dotfiles";
        };

        sshKeyPath = mkOption {
          type = types.str;
          default = "";
          description = "Path to SSH key for dotfiles Git access";
        };

        configName = mkOption {
          type = types.str;
          default = "";
          description = "Flake configuration name (e.g., 'user@x86_64-linux')";
        };
      };

      statusServer = {
        enable = mkEnableOption "HTTP status server for node monitoring";

        apiTokenFile = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Runtime bearer token file for status, logs and state; health stays public. Provision outside the Nix store and use TLS for remote clients. Null preserves unauthenticated access.";
        };

        tlsCertFile = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Runtime TLS certificate file (requires tlsKeyFile). Null preserves HTTP.";
        };

        tlsKeyFile = mkOption {
          type = types.nullOr types.str;
          default = null;
          description = "Runtime TLS private key file (requires tlsCertFile). Provision outside the Nix store.";
        };

        port = mkOption {
          type = types.port;
          default = 9100;
          description = "Port for the status server";
        };

        bindAddress = mkOption {
          type = types.str;
          default = "0.0.0.0";
          description = "Address to bind the status server to";
        };
      };
    };
  };
}
