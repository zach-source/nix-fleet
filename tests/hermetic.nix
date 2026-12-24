# Hermetic checks for nix-hermetic (github:zach-source/nix-hermetic).
#
# Go tests are one derivation per package. `files` names that package, its
# local imports, and cmd/nixfleet/vendor, so an edit outside that set does not
# change the derivation. The Go runner sets GOPROXY=off and will not take a
# vendor store path, so the tree is committed (see pkgs/nixfleet vendorHash).
#
# The NixOS VM test is the fleet action itself: a controller runs
# `nixfleet apply` and the target takes the closure over SSH.
{
  pkgs,
  lib,
  src,
  nixHermetic,
  mkNixOSFleetConfiguration,
}:

let
  system = pkgs.stdenv.hostPlatform.system;

  # nix-hermetic runs `go test` with GOPROXY=off and no hook for a store path,
  # so vendor/ has to be inside the filtered source. It is shared by every Go
  # test: editing it rebuilds them all, editing one package does not.
  goEnv = {
    GOTOOLCHAIN = "local";
    GOFLAGS = "-mod=vendor";
  };

  depFiles =
    rel: deps:
    [
      "cmd/nixfleet/go.mod"
      "cmd/nixfleet/go.sum"
      "cmd/nixfleet/vendor"
      "cmd/nixfleet/${rel}"
    ]
    ++ map (d: "cmd/nixfleet/${d}") deps;

  goTest = name: rel: deps: extraFiles: extraInputs: timeoutSec: {
    type = "go";
    tags = [ "pkg-${name}" ];
    directory = "cmd/nixfleet";
    testArgs = "./${rel}";
    files = depFiles rel deps ++ extraFiles;
    runtimeInputs = extraInputs;
    env = goEnv;
    inherit timeoutSec;
  };

  # Local import closure of each test package, not counting itself.
  # Transitive imports are included so `go test` can compile without the
  # rest of the module. Regenerate by walking Go imports under cmd/nixfleet
  # (test files tagged `integration` excluded; `go test` does not build them).
  goSpecs = {
    apply = goTest "apply" "internal/apply" [
      "internal/health"
      "internal/hostlock"
      "internal/inventory"
      "internal/k0s"
      "internal/nix"
      "internal/pki"
      "internal/preflight"
      "internal/reboot"
      "internal/ssh"
      "internal/state"
    ] [ ] [ ] 900;

    apt = goTest "apt" "internal/apt" [
      "internal/inventory"
      "internal/ssh"
    ] [ ] [ ] 900;

    hostlock = goTest "hostlock" "internal/hostlock" [
      "internal/inventory"
      "internal/ssh"
    ] [ ] [ ] 900;

    inventory = goTest "inventory" "internal/inventory" [ ] [ ] [ ] 900;

    juicefs = goTest "juicefs" "internal/juicefs" [
      "internal/inventory"
      "internal/ssh"
    ] [ ] [ ] 900;

    k0s = goTest "k0s" "internal/k0s" [
      "internal/hostlock"
      "internal/inventory"
      "internal/ssh"
      "internal/state"
    ] [ ] [ ] 900;

    nix = goTest "nix" "internal/nix" [
      "internal/hostlock"
      "internal/inventory"
      "internal/reboot"
      "internal/ssh"
      "internal/state"
    ] [ ] [ ] 900;

    nodestatus = goTest "nodestatus" "internal/nodestatus" [ ] [ ] [ ] 900;

    osupdate = goTest "osupdate" "internal/osupdate" [
      "internal/hostlock"
      "internal/inventory"
      "internal/ssh"
      "internal/state"
    ] [ ] [ ] 900;

    pki = goTest "pki" "internal/pki" [
      "internal/inventory"
      "internal/ssh"
    ] [ ] [ ] 900;

    preflight = goTest "preflight" "internal/preflight" [
      "internal/hostlock"
      "internal/inventory"
      "internal/ssh"
      "internal/state"
    ] [ ] [ ] 900;

    pullmode = goTest "pullmode" "internal/pullmode" [
      "internal/hostlock"
      "internal/inventory"
      "internal/ssh"
    ] [ ] [ ] 900;

    reboot = goTest "reboot" "internal/reboot" [
      "internal/hostlock"
      "internal/inventory"
      "internal/ssh"
      "internal/state"
    ] [ ] [ ] 900;

    secrets = goTest "secrets" "internal/secrets" [
      "internal/inventory"
      "internal/ssh"
    ] [ ] [ ] 900;

    server = goTest "server" "internal/server" [
      "internal/apply"
      "internal/apt"
      "internal/health"
      "internal/hostlock"
      "internal/inventory"
      "internal/k0s"
      "internal/nix"
      "internal/osupdate"
      "internal/pki"
      "internal/preflight"
      "internal/pullmode"
      "internal/reboot"
      "internal/ssh"
      "internal/state"
    ] [ ] [ pkgs.nodejs ] 1200;

    ssh = goTest "ssh" "internal/ssh" [ "internal/inventory" ] [ ] [ ] 900;

    state = goTest "state" "internal/state" [
      "internal/hostlock"
      "internal/inventory"
      "internal/ssh"
    ] [ ] [ ] 900;

    synology = goTest "synology" "internal/synology" [ ] [ ] [ ] 900;
  };

  # Package main imports every internal package, and several of its tests read
  # the repo outside cmd/nixfleet. One derivation covers that package. The
  # per-package tests above stay narrow.
  #
  # repo_hygiene_test.go needs a .git work tree. The filtered source is a
  # copy, so that test skips itself. It still runs in the GitHub Actions
  # `go test` job, which has a checkout.
  cliFiles = [
    "cmd/nixfleet"
    ".github/workflows"
    "flake.nix"
    "flake.lock"
    "CLAUDE.md"
    "pkgs/nixfleet/default.nix"
    "devenv.nix"
    "devenv.yaml"
    "modules"
    "netboot"
    "backends/ubuntu/compile.nix"
    "scripts/bootstrap-ubuntu.sh"
    "installer/nixfleet-late-commands.sh"
  ];

  goCli = {
    type = "go";
    tags = [ "pkg-cli" ];
    directory = "cmd/nixfleet";
    testArgs = ".";
    files = cliFiles;
    env = goEnv;
    timeoutSec = 1200;
  };

  nodeDashboard = {
    type = "node";
    tags = [ "dashboard" ];
    files = [
      "cmd/nixfleet/internal/server/ui_test.cjs"
      "cmd/nixfleet/internal/server/ui/app.js"
    ];
    testArgs = "cmd/nixfleet/internal/server/ui_test.cjs";
    timeoutSec = 120;
  };

  vmKey = pkgs.runCommand "nixfleet-vm-ssh-key" { nativeBuildInputs = [ pkgs.openssh ]; } ''
    mkdir -p "$out"
    ssh-keygen -t ed25519 -N "" -C nixfleet-vm -f "$out/id_ed25519"
  '';

  # Closure the controller deploys. Built on the host; the guest flake only
  # points at it, so the VM does not evaluate this repo or download nixpkgs.
  desiredSystem =
    (mkNixOSFleetConfiguration {
      inherit system;
      modules = [
        {
          imports = [ "${pkgs.path}/nixos/modules/testing/test-instrumentation.nix" ];
          nixfleet.host = {
            name = "target";
            base = "nixos";
            addr = "target";
          };
          nixfleet.files."/etc/nixfleet-marker".text = "applied-by-controller\n";
          system.stateVersion = "24.11";
          documentation.enable = false;
          boot.loader.grub.enable = false;
          # switch-to-configuration switch installs a bootloader. This VM has
          # nowhere to install one; activation still writes the etc file.
          system.build.installBootLoader = pkgs.writeShellScript "nixfleet-vm-bootloader" "exit 0";
          fileSystems."/" = {
            device = "nodev";
            fsType = "tmpfs";
          };
          networking.hostName = "target";
          services.openssh.enable = true;
        }
      ];
    }).config.system.build.toplevel;

  guestFlake = pkgs.writeText "nixfleet-vm-flake.nix" ''
    {
      outputs = _: {
        nixosConfigurations.target.config.system.build.toplevel =
          builtins.storePath "${desiredSystem}";
      };
    }
  '';

  guestInventory = pkgs.writeText "nixfleet-vm-inventory.yaml" ''
    hosts:
      target:
        base: nixos
        addr: target
        ssh_user: root
        ssh_key: /root/.ssh/id_ed25519
  '';

  vmApply = {
    type = "nixos";
    tags = [ "fleet" ];
    # Node modules override the runner's mkDefault memory/disk. A second
    # mkDefault here conflicts with those.
    extra.globalTimeout = 40 * 60;
    nodes.controller =
      { lib, ... }:
      {
        virtualisation.memorySize = 1280;
        virtualisation.diskSize = 4096;
        virtualisation.additionalPaths = [ desiredSystem ];
        networking.hostName = "controller";
        # The test store is a virtiofs mount. OpenSSH refuses the systemd
        # ssh_config.d drop-in there ("Bad owner or permissions"), and
        # `nix copy` then never connects. A config with no Include avoids it.
        environment.etc."ssh/ssh_config".text = lib.mkForce ''
          Host *
            StrictHostKeyChecking yes
            UserKnownHostsFile ~/.ssh/known_hosts
            GlobalKnownHostsFile /dev/null
        '';
        environment.systemPackages = [
          pkgs.nixfleet
          pkgs.nix
          pkgs.openssh
        ];
        nix.settings.experimental-features = [
          "nix-command"
          "flakes"
        ];
        # Nested sandboxes cannot see /dev/kvm. The apply only realises a
        # path that is already in the store.
        nix.settings.sandbox = false;
      };
    nodes.target =
      { ... }:
      {
        virtualisation.memorySize = 1280;
        virtualisation.diskSize = 12288;
        # nix copy has to add the closure. The default test store is a
        # read-only mount of the host store.
        virtualisation.writableStore = true;
        networking.hostName = "target";
        services.openssh.enable = true;
        services.openssh.settings.PermitRootLogin = "prohibit-password";
        users.users.root.openssh.authorizedKeys.keyFiles = [ "${vmKey}/id_ed25519.pub" ];
        nix.settings.experimental-features = [
          "nix-command"
          "flakes"
        ];
      };
    testScript = ''
      start_all()
      target.wait_for_unit("sshd.service")
      target.wait_for_open_port(22)
      # The waits above run inside target. The controller's network can come up
      # later, so wait until it can scan target's sshd over IPv4.
      controller.wait_until_succeeds("ssh-keyscan -4 -T 5 target | grep . >/dev/null", timeout=120)

      controller.succeed(
          """
          set -eu
          mkdir -p /root/.ssh /root/fleet
          install -m 600 ${vmKey}/id_ed25519 /root/.ssh/id_ed25519
          cp ${vmKey}/id_ed25519.pub /root/.ssh/id_ed25519.pub
          cp ${guestFlake} /root/fleet/flake.nix
          cp ${guestInventory} /root/fleet/inventory.yaml
          # x/crypto/ssh/knownhosts rejects the whole file if any line uses an
          # algorithm it does not know (OpenSSH 10 offers ssh-mldsa44-ed25519).
          ssh-keyscan -4 -T 20 target \
            | awk '$2 ~ /^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp256|ecdsa-sha2-nistp384|ecdsa-sha2-nistp521)$/' \
            > /root/.ssh/known_hosts
          test -s /root/.ssh/known_hosts
          """
      )
      # switch-to-configuration restarts sshd, so the Go client's channel often
      # closes without an exit status after the new /etc is already in place.
      # The backdoor is not that SSH session; the marker is the proof.
      status, output = controller.execute(
          "${pkgs.nixfleet}/bin/nixfleet apply"
          " --fail-on-error"
          " -i /root/fleet/inventory.yaml"
          " -f /root/fleet"
          " --skip-health --skip-state",
          check_return=False,
      )
      print(output)
      if status != 0:
          print("apply exited", status)
      print(target.execute("ls -ld /etc/nixfleet-marker /etc/static/nixfleet-marker; readlink -f /etc/nixfleet-marker || true", check_return=False))
      target.succeed("grep -q applied-by-controller /etc/nixfleet-marker")
      target.succeed("test -L /etc/nixfleet-marker -o -L /etc/static/nixfleet-marker")
    '';
  };

  tests = {
    "node-dashboard" = nodeDashboard;
    "vm-apply" = vmApply;
    "go-cli" = goCli;
  }
  // lib.mapAttrs' (name: spec: lib.nameValuePair "go-${name}" spec) goSpecs;

  hermetic = nixHermetic.lib.mkHermetic { inherit pkgs; };

  result = hermetic.mkChecks {
    inherit src tests;
    sbom = {
      enable = true;
      flakeLock = src + "/flake.lock";
      spdx = true;
    };
  };
in
{
  checks = result.checks;
  packages = result.packages // {
    hermetic = nixHermetic.packages.${system}.hermetic;
    hermetic-manifest = pkgs.writeText "hermetic-manifest.json" (builtins.toJSON result.manifest);
  };
}
